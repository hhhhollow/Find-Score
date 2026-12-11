"""Strict TLS verification with automatic RFC 5280 AIA intermediate recovery.

Some university servers (such as jwxt.bistu.edu.cn) omit intermediate CA
certificates in their TLS handshake. Rather than hardcoding a single
intermediate PEM that breaks whenever the server rotates certificates, this
module:

1. Trusts both certifi and OS-maintained root CAs with
   ``VERIFY_X509_PARTIAL_CHAIN`` disabled so non-self-signed intermediates can
   never act as trust anchors on their own.
2. When a TLS handshake fails with ``unable to get local issuer certificate``
   (OpenSSL verify codes 20 / 21), inspects the peer leaf certificate's
   Authority Information Access (AIA) ``caIssuers`` URIs and recursively
   fetches missing intermediate CA certificates (DER, PEM, or PKCS#7).
3. Rejects any self-signed, non-CA, or expired certificate from AIA/cache and
   cryptographically verifies the complete TLS chain (including hostname)
   against trusted roots before caching the verified intermediates to disk.
"""

from __future__ import annotations

import ipaddress
import re
import socket
import ssl
import time
import urllib.parse
from collections.abc import Sequence
from dataclasses import dataclass
from datetime import UTC, datetime
from pathlib import Path

import certifi
import requests
from requests.adapters import HTTPAdapter
from urllib3.connection import HTTPConnection, HTTPSConnection
from urllib3.connectionpool import HTTPConnectionPool, HTTPSConnectionPool
from urllib3.exceptions import NewConnectionError
from urllib3.util.ssl_ import create_urllib3_context

from .storage import CA_CACHE_FILE, atomic_write_text

_OID_BASIC_CONSTRAINTS = b"\x55\x1d\x13"  # 2.5.29.19
_OID_AIA = b"\x2b\x06\x01\x05\x05\x07\x01\x01"  # 1.3.6.1.5.5.7.1.1
_OID_CA_ISSUERS = b"\x2b\x06\x01\x05\x05\x07\x30\x02"  # 1.3.6.1.5.5.7.48.2
_OID_PKCS7_SIGNED_DATA = b"\x2a\x86\x48\x86\xf7\x0d\x01\x07\x02"  # 1.2.840.113549.1.7.2

_PEM_CERT_RE = re.compile(
    rb"-----BEGIN CERTIFICATE-----\s+[A-Za-z0-9+/=\s]+?\s+-----END CERTIFICATE-----"
)
_UTC_TIME_RE = re.compile(r"^(\d{2})(\d{2})(\d{2})(\d{2})(\d{2})(\d{2})?Z$")
_GEN_TIME_RE = re.compile(r"^(\d{4})(\d{2})(\d{2})(\d{2})(\d{2})(\d{2})?(?:\.\d+)?Z$")

_MISSING_ISSUER_VERIFY_CODES = frozenset({20, 21})
_MISSING_ISSUER_MARKERS = (
    "unable to get local issuer certificate",
    "unable to verify the first certificate",
)

MAX_ASN1_DEPTH = 16
MAX_AIA_DEPTH = 4
MAX_AIA_CERTS = 8
MAX_AIA_REDIRECTS = 2
MAX_AIA_RESPONSE_BYTES = 64 * 1024
MAX_CACHED_INTERMEDIATES = 16
AIA_TIMEOUT: tuple[float, float] = (3.0, 5.0)
TLS_PROBE_TIMEOUT = 5.0


class Asn1Error(ValueError):
    """Malformed ASN.1 DER/BER structure."""


@dataclass(frozen=True)
class CertInfo:
    der: bytes
    pem: str
    issuer_der: bytes
    subject_der: bytes
    not_after: float | None
    is_ca: bool
    ca_issuers: tuple[str, ...]

    @property
    def is_self_signed(self) -> bool:
        return self.issuer_der == self.subject_der


def _read_tlv(
    data: bytes,
    offset: int,
    end: int,
    *,
    depth: int = 0,
) -> tuple[int, bytes, bytes, int]:
    """Read one ASN.1 DER/BER TLV element: (tag, raw_tlv, value, next_offset)."""
    if depth > MAX_ASN1_DEPTH:
        raise Asn1Error("ASN.1 nesting depth exceeded")
    if offset >= end:
        raise Asn1Error("Unexpected end of ASN.1 data")

    start = offset
    first_tag = data[offset]
    offset += 1
    is_constructed = bool(first_tag & 0x20)

    if (first_tag & 0x1F) == 0x1F:
        # High-tag-number form
        tag = first_tag
        while True:
            if offset >= end:
                raise Asn1Error("Truncated high-tag-number")
            octet = data[offset]
            offset += 1
            tag = (tag << 8) | octet
            if not (octet & 0x80):
                break
    else:
        tag = first_tag

    if offset >= end:
        raise Asn1Error("Truncated ASN.1 length")

    length_byte = data[offset]
    offset += 1

    if length_byte < 0x80:
        length = length_byte
        value_start = offset
        value_end = value_start + length
        if value_end > end:
            raise Asn1Error("ASN.1 element extends beyond buffer")
        return tag, data[start:value_end], data[value_start:value_end], value_end

    if length_byte == 0x80:
        if not is_constructed:
            raise Asn1Error("Indefinite length on primitive ASN.1 element")
        value_start = offset
        cursor = offset
        while True:
            if cursor + 2 > end:
                raise Asn1Error("Unterminated indefinite-length ASN.1 element")
            if data[cursor] == 0x00 and data[cursor + 1] == 0x00:
                value_end = cursor
                next_offset = cursor + 2
                return tag, data[start:next_offset], data[value_start:value_end], next_offset
            _, _, _, cursor = _read_tlv(data, cursor, end, depth=depth + 1)

    num_octets = length_byte & 0x7F
    if num_octets > 4 or offset + num_octets > end:
        raise Asn1Error("Invalid ASN.1 definite length")
    length = int.from_bytes(data[offset : offset + num_octets], "big")
    offset += num_octets
    value_start = offset
    value_end = value_start + length
    if value_end > end:
        raise Asn1Error("ASN.1 element extends beyond buffer")
    return tag, data[start:value_end], data[value_start:value_end], value_end


def _iter_tlv(
    data: bytes,
    *,
    depth: int = 0,
) -> list[tuple[int, bytes, bytes]]:
    items: list[tuple[int, bytes, bytes]] = []
    offset = 0
    end = len(data)
    while offset < end:
        tag, raw, value, offset = _read_tlv(data, offset, end, depth=depth)
        items.append((tag, raw, value))
    return items


def _parse_asn1_time(tag: int, value: bytes) -> float | None:
    try:
        text = value.decode("ascii")
    except UnicodeDecodeError:
        return None

    if tag == 0x17:
        match = _UTC_TIME_RE.match(text)
        if not match:
            return None
        yy, month, day, hour, minute, second = match.groups()
        year_2 = int(yy)
        year = 1900 + year_2 if year_2 >= 50 else 2000 + year_2
    elif tag == 0x18:
        match = _GEN_TIME_RE.match(text)
        if not match:
            return None
        yyyy, month, day, hour, minute, second = match.groups()
        year = int(yyyy)
    else:
        return None

    try:
        dt = datetime(
            year,
            int(month),
            int(day),
            int(hour),
            int(minute),
            int(second or "0"),
            tzinfo=UTC,
        )
    except ValueError:
        return None
    return dt.timestamp()


def _parse_extensions(ext_wrapper_value: bytes) -> tuple[bool, tuple[str, ...]]:
    outer = _iter_tlv(ext_wrapper_value, depth=2)
    if len(outer) != 1 or outer[0][0] != 0x30:
        return False, ()

    is_ca = False
    ca_issuers: list[str] = []

    for tag, _, ext_value in _iter_tlv(outer[0][2], depth=3):
        if tag != 0x30:
            continue
        fields = _iter_tlv(ext_value, depth=4)
        if len(fields) < 2 or fields[0][0] != 0x06:
            continue

        oid = fields[0][2]
        value_field = fields[-1]
        if value_field[0] != 0x04:
            continue
        payload = value_field[2]

        if oid == _OID_BASIC_CONSTRAINTS:
            try:
                bc_outer = _iter_tlv(payload, depth=5)
                if len(bc_outer) == 1 and bc_outer[0][0] == 0x30:
                    bc_fields = _iter_tlv(bc_outer[0][2], depth=6)
                    if (
                        bc_fields
                        and bc_fields[0][0] == 0x01
                        and len(bc_fields[0][2]) == 1
                        and bc_fields[0][2] != b"\x00"
                    ):
                        is_ca = True
            except Asn1Error:
                pass
        elif oid == _OID_AIA:
            try:
                aia_outer = _iter_tlv(payload, depth=5)
                if len(aia_outer) != 1 or aia_outer[0][0] != 0x30:
                    continue
                for desc_tag, _, desc_val in _iter_tlv(aia_outer[0][2], depth=6):
                    if desc_tag != 0x30:
                        continue
                    desc_fields = _iter_tlv(desc_val, depth=7)
                    if len(desc_fields) != 2:
                        continue
                    method_tag, _, method_oid = desc_fields[0]
                    loc_tag, _, loc_val = desc_fields[1]
                    if method_tag == 0x06 and method_oid == _OID_CA_ISSUERS and loc_tag == 0x86:
                        try:
                            uri = loc_val.decode("ascii").strip()
                        except UnicodeDecodeError:
                            continue
                        if uri and uri not in ca_issuers:
                            ca_issuers.append(uri)
            except Asn1Error:
                pass

    return is_ca, tuple(ca_issuers)


def parse_x509_der(der: bytes) -> CertInfo:
    """Parse an X.509 DER certificate into metadata needed for AIA verification."""
    if not der:
        raise Asn1Error("Empty certificate")

    tag, _, cert_value, next_offset = _read_tlv(der, 0, len(der))
    if tag != 0x30 or next_offset != len(der):
        raise Asn1Error("Certificate is not a single ASN.1 SEQUENCE")

    cert_fields = _iter_tlv(cert_value, depth=1)
    if len(cert_fields) < 3 or cert_fields[0][0] != 0x30:
        raise Asn1Error("Malformed X.509 Certificate structure")

    tbs_fields = _iter_tlv(cert_fields[0][2], depth=2)
    idx = 0
    if tbs_fields and tbs_fields[0][0] == 0xA0:
        idx = 1

    # serialNumber, signature, issuer, validity, subject, subjectPublicKeyInfo
    if len(tbs_fields) < idx + 6:
        raise Asn1Error("Incomplete TBSCertificate")

    issuer_tag, issuer_der, _ = tbs_fields[idx + 2]
    validity_tag, _, validity_val = tbs_fields[idx + 3]
    subject_tag, subject_der, _ = tbs_fields[idx + 4]
    if issuer_tag != 0x30 or validity_tag != 0x30 or subject_tag != 0x30:
        raise Asn1Error("Invalid issuer, validity, or subject in TBSCertificate")

    not_after: float | None = None
    validity_fields = _iter_tlv(validity_val, depth=3)
    if len(validity_fields) == 2:
        not_after = _parse_asn1_time(validity_fields[1][0], validity_fields[1][2])

    is_ca = False
    ca_issuers: tuple[str, ...] = ()
    for field_tag, _, field_val in tbs_fields[idx + 6 :]:
        if field_tag == 0xA3:
            is_ca, ca_issuers = _parse_extensions(field_val)
            break

    pem = ssl.DER_cert_to_PEM_cert(der).strip()
    return CertInfo(
        der=der,
        pem=pem,
        issuer_der=issuer_der,
        subject_der=subject_der,
        not_after=not_after,
        is_ca=is_ca,
        ca_issuers=ca_issuers,
    )


def _extract_pkcs7_certs(payload: bytes) -> list[CertInfo]:
    """Extract X.509 certificates from a DER/BER PKCS#7 SignedData certs-only bundle."""
    tag, _, content_info, next_offset = _read_tlv(payload, 0, len(payload))
    if tag != 0x30 or next_offset != len(payload):
        return []

    fields = _iter_tlv(content_info, depth=1)
    if len(fields) < 2 or fields[0][0] != 0x06 or fields[0][2] != _OID_PKCS7_SIGNED_DATA:
        return []
    if fields[1][0] != 0xA0:
        return []

    signed_data_wrapper = _iter_tlv(fields[1][2], depth=2)
    if len(signed_data_wrapper) != 1 or signed_data_wrapper[0][0] != 0x30:
        return []

    certs: list[CertInfo] = []
    for sd_tag, _, sd_val in _iter_tlv(signed_data_wrapper[0][2], depth=3):
        if sd_tag != 0xA0:
            continue
        for cert_tag, cert_raw, _ in _iter_tlv(sd_val, depth=4):
            if cert_tag != 0x30:
                continue
            try:
                certs.append(parse_x509_der(cert_raw))
            except Asn1Error:
                continue
    return certs


def extract_certs_from_payload(payload: bytes) -> list[CertInfo]:
    """Parse DER X.509, PEM X.509 bundle, or DER/BER PKCS#7 certs-only payload."""
    if not payload or len(payload) > MAX_AIA_RESPONSE_BYTES:
        return []

    if b"-----BEGIN CERTIFICATE-----" in payload:
        certs: list[CertInfo] = []
        for match in _PEM_CERT_RE.finditer(payload):
            try:
                pem_text = match.group(0).decode("ascii")
                der = ssl.PEM_cert_to_DER_cert(pem_text)
                certs.append(parse_x509_der(der))
            except (UnicodeDecodeError, ValueError, Asn1Error):
                continue
        return certs

    try:
        return [parse_x509_der(payload)]
    except Asn1Error:
        pass

    try:
        return _extract_pkcs7_certs(payload)
    except Asn1Error:
        return []


def is_valid_intermediate(cert: CertInfo, *, now: float | None = None) -> bool:
    """Only accept non-expired, non-self-signed CA certificates as intermediates."""
    if not cert.is_ca or cert.is_self_signed:
        return False
    check_time = time.time() if now is None else now
    return cert.not_after is not None and cert.not_after > check_time


def _is_global_ip(raw_ip: str) -> bool:
    try:
        ip = ipaddress.ip_address(raw_ip)
    except ValueError:
        return False
    if isinstance(ip, ipaddress.IPv6Address) and ip.ipv4_mapped is not None:
        ip = ip.ipv4_mapped
    return ip.is_global and not ip.is_multicast


def _is_safe_aia_url(url: str) -> bool:
    try:
        parsed = urllib.parse.urlsplit(url)
    except ValueError:
        return False

    scheme = parsed.scheme.lower()
    if scheme not in {"http", "https"}:
        return False
    if not parsed.hostname or parsed.username is not None or parsed.password is not None:
        return False
    try:
        port = parsed.port
    except ValueError:
        return False
    if port not in {None, 80, 443}:
        return False

    hostname = parsed.hostname
    try:
        ipaddress.ip_address(hostname)
    except ValueError:
        pass
    else:
        return _is_global_ip(hostname)

    resolved_port = port or (443 if scheme == "https" else 80)
    try:
        infos = socket.getaddrinfo(hostname, resolved_port, type=socket.SOCK_STREAM)
    except OSError:
        return False
    if not infos:
        return False
    return all(_is_global_ip(str(info[4][0])) for info in infos)


class _GlobalPeerMixin:
    """Re-check the *connected* peer address to defeat DNS-rebinding TOCTOU.

    ``_is_safe_aia_url`` resolves the hostname before the request, but urllib3
    resolves it again when connecting. Validating ``getpeername()`` on the real
    socket guarantees we never talk to loopback/private/link-local addresses.
    """

    def _new_conn(self) -> socket.socket:
        sock = super()._new_conn()  # type: ignore[misc]
        try:
            peer_ip = str(sock.getpeername()[0])
        except OSError:
            sock.close()
            raise
        if not _is_global_ip(peer_ip):
            sock.close()
            raise NewConnectionError(self, f"AIA 地址解析到非公网 IP，已拒绝: {peer_ip}")  # type: ignore[arg-type]
        return sock


class _GlobalHTTPConnection(_GlobalPeerMixin, HTTPConnection):
    pass


class _GlobalHTTPSConnection(_GlobalPeerMixin, HTTPSConnection):
    pass


class _GlobalHTTPConnectionPool(HTTPConnectionPool):
    ConnectionCls = _GlobalHTTPConnection  # pyright: ignore[reportAssignmentType]


class _GlobalHTTPSConnectionPool(HTTPSConnectionPool):
    ConnectionCls = _GlobalHTTPSConnection  # pyright: ignore[reportAssignmentType]


class _GlobalOnlyAdapter(HTTPAdapter):
    def init_poolmanager(self, *args: object, **kwargs: object) -> None:
        super().init_poolmanager(*args, **kwargs)  # type: ignore[arg-type]
        self.poolmanager.pool_classes_by_scheme = {
            "http": _GlobalHTTPConnectionPool,
            "https": _GlobalHTTPSConnectionPool,
        }


def _aia_session() -> requests.Session:
    session = requests.Session()
    session.trust_env = False
    adapter = _GlobalOnlyAdapter(max_retries=0)
    session.mount("http://", adapter)
    session.mount("https://", adapter)
    return session


def _fetch_aia_payload(url: str, *, max_redirects: int = MAX_AIA_REDIRECTS) -> bytes | None:
    current_url = url
    with _aia_session() as session:
        for _ in range(max_redirects + 1):
            if not _is_safe_aia_url(current_url):
                return None
            try:
                response = session.get(
                    current_url,
                    timeout=AIA_TIMEOUT,
                    allow_redirects=False,
                    stream=True,
                )
            except requests.RequestException:
                return None

            try:
                if response.status_code in {301, 302, 303, 307, 308}:
                    location = response.headers.get("Location")
                    if not location:
                        return None
                    current_url = urllib.parse.urljoin(current_url, location)
                    continue
                if response.status_code != 200:
                    return None

                chunks: list[bytes] = []
                total = 0
                for chunk in response.iter_content(chunk_size=4096):
                    if not chunk:
                        continue
                    total += len(chunk)
                    if total > MAX_AIA_RESPONSE_BYTES:
                        return None
                    chunks.append(chunk)
                return b"".join(chunks)
            except requests.RequestException:
                return None
            finally:
                response.close()
    return None


def _parse_valid_intermediate_pems(
    pems: Sequence[str],
    *,
    now: float | None = None,
) -> list[CertInfo]:
    valid: list[CertInfo] = []
    seen_ders: set[bytes] = set()
    for raw in pems:
        for cert in extract_certs_from_payload(raw.encode("ascii", errors="ignore")):
            if cert.der in seen_ders:
                continue
            if not is_valid_intermediate(cert, now=now):
                continue
            seen_ders.add(cert.der)
            valid.append(cert)
    return valid


def load_cached_intermediates(
    cache_path: Path | None = None,
    *,
    now: float | None = None,
) -> list[str]:
    """Load non-expired, non-self-signed CA intermediate PEMs from local cache."""
    path = CA_CACHE_FILE if cache_path is None else cache_path
    try:
        text = path.read_text(encoding="ascii", errors="ignore")
    except OSError:
        return []
    return [cert.pem for cert in _parse_valid_intermediate_pems([text], now=now)]


def save_cached_intermediates(
    new_pems: Sequence[str],
    cache_path: Path | None = None,
    *,
    now: float | None = None,
) -> None:
    """Persist verified intermediate CA PEMs atomically, pruning expired entries."""
    path = CA_CACHE_FILE if cache_path is None else cache_path
    existing = load_cached_intermediates(path, now=now)
    merged = _parse_valid_intermediate_pems([*new_pems, *existing], now=now)
    if not merged:
        return
    selected = [cert.pem for cert in merged[:MAX_CACHED_INTERMEDIATES]]
    atomic_write_text(path, "\n".join(selected) + "\n", mode=0o600)


def build_ssl_context(
    *,
    extra_pems: Sequence[str] = (),
    load_cache: bool = True,
    cache_path: Path | None = None,
) -> ssl.SSLContext:
    """Build a strict TLS context using certifi + OS roots + verified intermediates.

    ``VERIFY_X509_PARTIAL_CHAIN`` is explicitly cleared so any intermediate CA
    certificate loaded into the verify store still must chain cryptographically
    all the way to a self-signed trusted root CA.
    """
    context = create_urllib3_context()
    context.verify_flags &= ~ssl.VERIFY_X509_PARTIAL_CHAIN
    context.load_verify_locations(cafile=certifi.where())
    try:
        context.load_default_certs(ssl.Purpose.SERVER_AUTH)
    except OSError:
        pass

    candidate_pems: list[str] = []
    if load_cache:
        candidate_pems.extend(load_cached_intermediates(cache_path))
    candidate_pems.extend(extra_pems)

    valid_intermediates = _parse_valid_intermediate_pems(candidate_pems)
    if valid_intermediates:
        cadata = "\n".join(cert.pem for cert in valid_intermediates)
        context.load_verify_locations(cadata=cadata)

    return context


def is_missing_issuer_ssl_error(error: BaseException) -> bool:
    """Return True if an exception chain contains a missing-issuer SSL failure."""
    stack: list[BaseException] = [error]
    seen: set[int] = set()

    while stack:
        current = stack.pop()
        obj_id = id(current)
        if obj_id in seen:
            continue
        seen.add(obj_id)

        if isinstance(current, ssl.SSLCertVerificationError):
            verify_code = getattr(current, "verify_code", None)
            if verify_code in _MISSING_ISSUER_VERIFY_CODES:
                return True
            message = str(current).lower()
            if any(marker in message for marker in _MISSING_ISSUER_MARKERS):
                return True
        elif isinstance(current, ssl.SSLError):
            message = str(current).lower()
            if any(marker in message for marker in _MISSING_ISSUER_MARKERS):
                return True

        if current.__cause__ is not None:
            stack.append(current.__cause__)
        if current.__context__ is not None:
            stack.append(current.__context__)
        for arg in current.args:
            if isinstance(arg, BaseException):
                stack.append(arg)

    return False


def fetch_peer_leaf_cert_der(
    host: str,
    port: int = 443,
    *,
    timeout: float = TLS_PROBE_TIMEOUT,
) -> bytes:
    """Inspect a server's TLS leaf certificate DER without transmitting HTTP data."""
    probe_ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
    probe_ctx.check_hostname = False
    probe_ctx.verify_mode = ssl.CERT_NONE
    with (
        socket.create_connection((host, port), timeout=timeout) as sock,
        probe_ctx.wrap_socket(sock, server_hostname=host) as ssock,
    ):
        der = ssock.getpeercert(binary_form=True)
        if not der:
            raise Asn1Error("Server did not present a peer certificate")
        return der


def verify_tls_handshake(
    host: str,
    port: int,
    context: ssl.SSLContext,
    *,
    timeout: float = TLS_PROBE_TIMEOUT,
) -> None:
    """Perform a strict verified TLS handshake (including hostname verification)."""
    with (
        socket.create_connection((host, port), timeout=timeout) as sock,
        context.wrap_socket(sock, server_hostname=host),
    ):
        return


def discover_missing_intermediates(
    host: str,
    port: int = 443,
    *,
    cache_path: Path | None = None,
    timeout: float = TLS_PROBE_TIMEOUT,
) -> list[str]:
    """Chase AIA ``caIssuers`` links, strictly verify full chain, and cache PEMs.

    Returns the verified intermediate PEM list on success, or ``[]`` if the
    chain cannot be completed and strictly verified against trusted root CAs.
    """
    try:
        leaf_der = fetch_peer_leaf_cert_der(host, port, timeout=timeout)
        leaf = parse_x509_der(leaf_der)
    except (OSError, ssl.SSLError, Asn1Error):
        return []

    frontier = list(leaf.ca_issuers)
    if not frontier:
        return []

    seen_urls: set[str] = set()
    seen_ders: set[bytes] = {leaf.der}
    candidates: list[CertInfo] = []

    for _ in range(MAX_AIA_DEPTH):
        if not frontier or len(candidates) >= MAX_AIA_CERTS:
            break

        newly_added: list[CertInfo] = []
        for url in frontier:
            if url in seen_urls or len(candidates) >= MAX_AIA_CERTS:
                continue
            seen_urls.add(url)
            payload = _fetch_aia_payload(url)
            if not payload:
                continue
            for cert in extract_certs_from_payload(payload):
                if cert.der in seen_ders or len(candidates) >= MAX_AIA_CERTS:
                    continue
                if not is_valid_intermediate(cert):
                    continue
                seen_ders.add(cert.der)
                candidates.append(cert)
                newly_added.append(cert)

        if not newly_added:
            break

        candidate_pems = [cert.pem for cert in candidates]
        verify_ctx = build_ssl_context(extra_pems=candidate_pems, load_cache=False)
        try:
            verify_tls_handshake(host, port, verify_ctx, timeout=timeout)
        except ssl.SSLCertVerificationError as error:
            if not is_missing_issuer_ssl_error(error):
                return []
            frontier = [
                next_url
                for cert in newly_added
                for next_url in cert.ca_issuers
                if next_url not in seen_urls
            ]
            continue
        except (OSError, ssl.SSLError):
            return []

        try:
            save_cached_intermediates(candidate_pems, cache_path=cache_path)
        except OSError:
            pass
        return candidate_pems

    return []
