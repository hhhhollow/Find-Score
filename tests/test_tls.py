import os
import socket
import ssl
import stat
import tempfile
import time
import unittest
from pathlib import Path
from unittest.mock import Mock, patch

import requests

from grade_monitor import tls


def _der_len(length: int) -> bytes:
    if length < 0x80:
        return bytes([length])
    encoded = length.to_bytes((length.bit_length() + 7) // 8, "big")
    return bytes([0x80 | len(encoded)]) + encoded


def _tlv(tag: int, content: bytes) -> bytes:
    return bytes([tag]) + _der_len(len(content)) + content


def _oid(encoded_body: bytes) -> bytes:
    return _tlv(0x06, encoded_body)


def _name(cn: str) -> bytes:
    # SEQUENCE { SET { SEQUENCE { OID(2.5.4.3), UTF8String(cn) } } }
    atv = _tlv(0x30, _oid(b"\x55\x04\x03") + _tlv(0x0C, cn.encode("utf-8")))
    return _tlv(0x30, _tlv(0x31, atv))


def _make_synthetic_cert_der(
    *,
    subject_cn: str,
    issuer_cn: str,
    not_before: bytes = b"250101000000Z",
    not_after: bytes = b"350101000000Z",
    not_after_tag: int = 0x17,
    is_ca: bool = False,
    ca_issuers: list[str] | None = None,
) -> bytes:
    version = _tlv(0xA0, _tlv(0x02, b"\x02"))  # v3
    serial = _tlv(0x02, b"\x01\x02")
    sig_alg = _tlv(0x30, _oid(b"\x2a\x86\x48\x86\xf7\x0d\x01\x01\x0b") + _tlv(0x05, b""))
    issuer = _name(issuer_cn)
    validity = _tlv(0x30, _tlv(0x17, not_before) + _tlv(not_after_tag, not_after))
    subject = _name(subject_cn)
    spki = _tlv(0x30, _tlv(0x03, b"\x00\x01\x02"))

    extensions: list[bytes] = []
    bc_seq = _tlv(0x30, _tlv(0x01, b"\xff") if is_ca else b"")
    extensions.append(_tlv(0x30, _oid(b"\x55\x1d\x13") + _tlv(0x01, b"\xff") + _tlv(0x04, bc_seq)))

    if ca_issuers:
        descs = b"".join(
            _tlv(0x30, _oid(b"\x2b\x06\x01\x05\x05\x07\x30\x02") + _tlv(0x86, uri.encode("ascii")))
            for uri in ca_issuers
        )
        extensions.append(_tlv(0x30, _oid(b"\x2b\x06\x01\x05\x05\x07\x01\x01") + _tlv(0x04, _tlv(0x30, descs))))

    ext_wrapper = _tlv(0xA3, _tlv(0x30, b"".join(extensions)))
    tbs = _tlv(0x30, version + serial + sig_alg + issuer + validity + subject + spki + ext_wrapper)
    return _tlv(0x30, tbs + sig_alg + _tlv(0x03, b"\x00\xaa\xbb"))


def _wrap_pkcs7(certs_der: list[bytes], *, indefinite: bool = False) -> bytes:
    certs_bytes = b"".join(certs_der)
    if indefinite:
        cert_set = b"\xa0\x80" + certs_bytes + b"\x00\x00"
        signed_data = (
            b"\x30\x80"
            + _tlv(0x02, b"\x01")
            + _tlv(0x31, b"")
            + _tlv(0x30, _oid(b"\x2a\x86\x48\x86\xf7\x0d\x01\x07\x01"))
            + cert_set
            + _tlv(0x31, b"")
            + b"\x00\x00"
        )
        content = b"\xa0\x80" + signed_data + b"\x00\x00"
        return b"\x30\x80" + _oid(b"\x2a\x86\x48\x86\xf7\x0d\x01\x07\x02") + content + b"\x00\x00"

    cert_set = _tlv(0xA0, certs_bytes)
    signed_data = _tlv(
        0x30,
        _tlv(0x02, b"\x01")
        + _tlv(0x31, b"")
        + _tlv(0x30, _oid(b"\x2a\x86\x48\x86\xf7\x0d\x01\x07\x01"))
        + cert_set
        + _tlv(0x31, b""),
    )
    return _tlv(
        0x30,
        _oid(b"\x2a\x86\x48\x86\xf7\x0d\x01\x07\x02") + _tlv(0xA0, signed_data),
    )


class TlsParserAndValidationTests(unittest.TestCase):
    def test_parse_leaf_with_aia_and_utctime(self) -> None:
        der = _make_synthetic_cert_der(
            subject_cn="*.bistu.edu.cn",
            issuer_cn="GlobalSign GCC R46 OV TLS CA 2025",
            not_after=b"270607080948Z",
            is_ca=False,
            ca_issuers=["http://secure.globalsign.com/cacert/gsgccr46ovtlsca2025.crt"],
        )
        info = tls.parse_x509_der(der)
        self.assertFalse(info.is_ca)
        self.assertFalse(info.is_self_signed)
        self.assertEqual(
            info.ca_issuers,
            ("http://secure.globalsign.com/cacert/gsgccr46ovtlsca2025.crt",),
        )
        self.assertIsNotNone(info.not_after)
        self.assertFalse(tls.is_valid_intermediate(info))

    def test_parse_generalized_time_and_intermediate_validity(self) -> None:
        der = _make_synthetic_cert_der(
            subject_cn="Future Intermediate CA",
            issuer_cn="GlobalSign Root R46",
            not_after=b"20550101000000Z",
            not_after_tag=0x18,
            is_ca=True,
        )
        info = tls.parse_x509_der(der)
        self.assertTrue(info.is_ca)
        self.assertFalse(info.is_self_signed)
        self.assertIsNotNone(info.not_after)
        self.assertTrue(tls.is_valid_intermediate(info, now=1700000000.0))

    def test_rejects_self_signed_and_expired_intermediates(self) -> None:
        self_signed = tls.parse_x509_der(
            _make_synthetic_cert_der(
                subject_cn="Rogue Root",
                issuer_cn="Rogue Root",
                is_ca=True,
            )
        )
        self.assertTrue(self_signed.is_self_signed)
        self.assertFalse(tls.is_valid_intermediate(self_signed))

        expired = tls.parse_x509_der(
            _make_synthetic_cert_der(
                subject_cn="Old CA",
                issuer_cn="Root CA",
                not_after=b"200101000000Z",
                is_ca=True,
            )
        )
        self.assertFalse(tls.is_valid_intermediate(expired, now=1700000000.0))

        unparseable_expiry = tls.parse_x509_der(
            _make_synthetic_cert_der(
                subject_cn="Bad Expiry CA",
                issuer_cn="Root CA",
                not_after=b"not-a-time",
                is_ca=True,
            )
        )
        self.assertIsNone(unparseable_expiry.not_after)
        self.assertFalse(tls.is_valid_intermediate(unparseable_expiry))

        # 0-byte ASN.1 BOOLEAN in BasicConstraints must not be treated as CA=True
        bad_bc_ext = _tlv(
            0x30,
            _oid(b"\x55\x1d\x13") + _tlv(0x04, _tlv(0x30, _tlv(0x01, b""))),
        )
        is_ca, _ = tls._parse_extensions(_tlv(0x30, bad_bc_ext))
        self.assertFalse(is_ca)

    def test_extract_certs_supports_der_pem_and_pkcs7_der_and_ber(self) -> None:
        c1 = _make_synthetic_cert_der(subject_cn="Inter 1", issuer_cn="Inter 2", is_ca=True)
        c2 = _make_synthetic_cert_der(subject_cn="Inter 2", issuer_cn="Root", is_ca=True)

        self.assertEqual(len(tls.extract_certs_from_payload(c1)), 1)

        pem_bundle = (
            ssl.DER_cert_to_PEM_cert(c1) + "\n" + ssl.DER_cert_to_PEM_cert(c2)
        ).encode("ascii")
        self.assertEqual(len(tls.extract_certs_from_payload(pem_bundle)), 2)

        p7_der = _wrap_pkcs7([c1, c2], indefinite=False)
        self.assertEqual([c.der for c in tls.extract_certs_from_payload(p7_der)], [c1, c2])

        p7_ber = _wrap_pkcs7([c1, c2], indefinite=True)
        self.assertEqual([c.der for c in tls.extract_certs_from_payload(p7_ber)], [c1, c2])

        self.assertEqual(tls.extract_certs_from_payload(b"x" * (tls.MAX_AIA_RESPONSE_BYTES + 1)), [])

    def test_malformed_der_raises_asn1_error(self) -> None:
        for bad in (b"", b"\x30\x85\x01\x02\x03\x04\x05", b"\x30\x10\x01\x01", b"\x04\x80\x00\x00"):
            with self.assertRaises(tls.Asn1Error):
                tls.parse_x509_der(bad)

    def test_ssrf_guard_blocks_private_schemes_ports_and_ips(self) -> None:
        blocked = [
            "file:///etc/passwd",
            "ftp://example.com/ca.crt",
            "http://user:pass@secure.globalsign.com/ca.crt",
            "http://secure.globalsign.com:8080/ca.crt",
            "http://127.0.0.1/ca.crt",
            "http://10.0.0.1/ca.crt",
            "http://169.254.169.254/latest/meta-data",
            "http://[::1]/ca.crt",
            "http://[::ffff:127.0.0.1]/ca.crt",
            "http://224.0.0.1/ca.crt",
            "http://[ff02::1]/ca.crt",
        ]
        for url in blocked:
            self.assertFalse(tls._is_safe_aia_url(url), f"Expected blocked: {url}")

        with patch(
            "grade_monitor.tls.socket.getaddrinfo",
            return_value=[(socket.AF_INET, socket.SOCK_STREAM, 6, "", ("192.168.1.10", 80))],
        ):
            self.assertFalse(tls._is_safe_aia_url("http://internal.example/ca.crt"))

        with patch(
            "grade_monitor.tls.socket.getaddrinfo",
            return_value=[(socket.AF_INET, socket.SOCK_STREAM, 6, "", ("104.18.21.226", 80))],
        ):
            self.assertTrue(tls._is_safe_aia_url("http://secure.globalsign.com/ca.crt"))

    def test_aia_fetch_rechecks_connected_peer_against_dns_rebinding(self) -> None:
        import http.server
        import threading

        hits: list[str] = []

        class Handler(http.server.BaseHTTPRequestHandler):
            def do_GET(self) -> None:
                hits.append(self.path)
                self.send_response(200)
                self.end_headers()
                self.wfile.write(b"internal-secret")

            def log_message(self, *args: object) -> None:
                return None

        server = http.server.HTTPServer(("127.0.0.1", 0), Handler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        url = f"http://127.0.0.1:{server.server_port}/ca.crt"

        # Simulate a rebinding hostname: the pre-flight DNS check sees a public IP,
        # but the actual connection lands on loopback.
        with patch("grade_monitor.tls._is_safe_aia_url", return_value=True):
            self.assertIsNone(tls._fetch_aia_payload(url))
        self.assertEqual(hits, [])

        # Sanity check: a plain session would have reached the internal server.
        self.assertEqual(requests.get(url, timeout=3).content, b"internal-secret")

    def test_cache_roundtrip_prunes_invalid_and_expired_certs(self) -> None:
        valid_der = _make_synthetic_cert_der(
            subject_cn="Valid Inter",
            issuer_cn="Trusted Root",
            not_after=b"400101000000Z",
            is_ca=True,
        )
        expired_der = _make_synthetic_cert_der(
            subject_cn="Expired Inter",
            issuer_cn="Trusted Root",
            not_after=b"200101000000Z",
            is_ca=True,
        )
        self_signed_der = _make_synthetic_cert_der(
            subject_cn="Self Signed",
            issuer_cn="Self Signed",
            not_after=b"400101000000Z",
            is_ca=True,
        )
        leaf_der = _make_synthetic_cert_der(
            subject_cn="Leaf",
            issuer_cn="Valid Inter",
            not_after=b"400101000000Z",
            is_ca=False,
        )

        with tempfile.TemporaryDirectory() as tmpdir:
            cache_path = Path(tmpdir) / "ca_intermediates.pem"
            tls.save_cached_intermediates(
                [
                    ssl.DER_cert_to_PEM_cert(valid_der),
                    ssl.DER_cert_to_PEM_cert(expired_der),
                    ssl.DER_cert_to_PEM_cert(self_signed_der),
                    ssl.DER_cert_to_PEM_cert(leaf_der),
                    ssl.DER_cert_to_PEM_cert(valid_der),
                ],
                cache_path=cache_path,
                now=time.time(),
            )
            mode = stat.S_IMODE(os.stat(cache_path).st_mode)
            self.assertEqual(mode, 0o600)

            loaded = tls.load_cached_intermediates(cache_path=cache_path)
            self.assertEqual(len(loaded), 1)
            self.assertEqual(ssl.PEM_cert_to_DER_cert(loaded[0]), valid_der)

    def test_build_ssl_context_clears_partial_chain_flag(self) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            ctx = tls.build_ssl_context(cache_path=Path(tmpdir) / "missing.pem")
            self.assertFalse(ctx.verify_flags & ssl.VERIFY_X509_PARTIAL_CHAIN)
            self.assertEqual(ctx.verify_mode, ssl.CERT_REQUIRED)
            self.assertTrue(ctx.check_hostname)

    def test_is_missing_issuer_ssl_error_detection(self) -> None:
        missing = ssl.SSLCertVerificationError(
            1,
            "[SSL: CERTIFICATE_VERIFY_FAILED] certificate verify failed: unable to get local issuer certificate",
        )
        missing.verify_code = 20
        wrapped = requests.exceptions.SSLError(missing)
        self.assertTrue(tls.is_missing_issuer_ssl_error(wrapped))

        expired = ssl.SSLCertVerificationError(1, "certificate has expired")
        expired.verify_code = 10
        self.assertFalse(tls.is_missing_issuer_ssl_error(requests.exceptions.SSLError(expired)))

    def test_discover_missing_intermediates_multihop_and_caches_verified_chain(self) -> None:
        leaf = _make_synthetic_cert_der(
            subject_cn="jwxt.bistu.edu.cn",
            issuer_cn="Inter 1",
            is_ca=False,
            ca_issuers=["http://ca.example/inter1.crt"],
        )
        inter1 = _make_synthetic_cert_der(
            subject_cn="Inter 1",
            issuer_cn="Inter 2",
            is_ca=True,
            ca_issuers=["http://ca.example/inter2.crt"],
        )
        inter2 = _make_synthetic_cert_der(
            subject_cn="Inter 2",
            issuer_cn="Root CA",
            is_ca=True,
        )

        first_fail = ssl.SSLCertVerificationError(1, "unable to get local issuer certificate")
        first_fail.verify_code = 20

        with tempfile.TemporaryDirectory() as tmpdir:
            cache_path = Path(tmpdir) / "ca_intermediates.pem"
            with (
                patch("grade_monitor.tls.fetch_peer_leaf_cert_der", return_value=leaf),
                patch(
                    "grade_monitor.tls._fetch_aia_payload",
                    side_effect=lambda u: inter1 if "inter1" in u else inter2,
                ),
                patch("grade_monitor.tls.build_ssl_context", return_value=Mock()) as build_ctx,
                patch(
                    "grade_monitor.tls.verify_tls_handshake",
                    side_effect=[first_fail, None],
                ) as verify_hs,
            ):
                pems = tls.discover_missing_intermediates(
                    "jwxt.bistu.edu.cn",
                    443,
                    cache_path=cache_path,
                )

            self.assertEqual(len(pems), 2)
            self.assertEqual(verify_hs.call_count, 2)
            self.assertEqual(build_ctx.call_count, 2)
            cached = tls.load_cached_intermediates(cache_path=cache_path)
            self.assertEqual(len(cached), 2)

    def test_discover_rejects_unverified_or_self_signed_aia_certs(self) -> None:
        leaf = _make_synthetic_cert_der(
            subject_cn="jwxt.bistu.edu.cn",
            issuer_cn="Rogue CA",
            is_ca=False,
            ca_issuers=["http://ca.example/rogue.crt"],
        )
        rogue_self_signed = _make_synthetic_cert_der(
            subject_cn="Rogue CA",
            issuer_cn="Rogue CA",
            is_ca=True,
        )

        with tempfile.TemporaryDirectory() as tmpdir:
            cache_path = Path(tmpdir) / "ca_intermediates.pem"
            with (
                patch("grade_monitor.tls.fetch_peer_leaf_cert_der", return_value=leaf),
                patch("grade_monitor.tls._fetch_aia_payload", return_value=rogue_self_signed),
                patch("grade_monitor.tls.verify_tls_handshake") as verify_hs,
            ):
                pems = tls.discover_missing_intermediates(
                    "jwxt.bistu.edu.cn",
                    443,
                    cache_path=cache_path,
                )

            self.assertEqual(pems, [])
            verify_hs.assert_not_called()
            self.assertFalse(cache_path.exists())

    def test_discover_aborts_without_caching_on_non_issuer_ssl_failure(self) -> None:
        leaf = _make_synthetic_cert_der(
            subject_cn="jwxt.bistu.edu.cn",
            issuer_cn="Inter 1",
            is_ca=False,
            ca_issuers=["http://ca.example/inter1.crt"],
        )
        inter1 = _make_synthetic_cert_der(
            subject_cn="Inter 1",
            issuer_cn="Untrusted Root",
            is_ca=True,
        )
        bad_err = ssl.SSLCertVerificationError(1, "Hostname mismatch")
        bad_err.verify_code = 62

        with tempfile.TemporaryDirectory() as tmpdir:
            cache_path = Path(tmpdir) / "ca_intermediates.pem"
            with (
                patch("grade_monitor.tls.fetch_peer_leaf_cert_der", return_value=leaf),
                patch("grade_monitor.tls._fetch_aia_payload", return_value=inter1),
                patch("grade_monitor.tls.build_ssl_context", return_value=Mock()),
                patch("grade_monitor.tls.verify_tls_handshake", side_effect=bad_err),
            ):
                pems = tls.discover_missing_intermediates(
                    "jwxt.bistu.edu.cn",
                    443,
                    cache_path=cache_path,
                )

            self.assertEqual(pems, [])
            self.assertFalse(cache_path.exists())


if __name__ == "__main__":
    unittest.main()
