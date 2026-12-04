import base64
import unittest
from unittest.mock import patch

from gmssl import sm2

from grade_monitor.crypto import encrypt_sm2

TEST_PUB_KEY = "BN6l0mvj55Fvvas/vgLD8/xYTA9Ni1+zsKivNpJJ1Scw7th3Wr3ZH/+GnF/rdULFRQR7Zs05t9Zz7z5MbQlvnm0="


class CryptoTests(unittest.TestCase):
    def test_encrypt_sm2_valid(self) -> None:
        cipher_b64 = encrypt_sm2("hello_bistu", TEST_PUB_KEY)
        self.assertIsInstance(cipher_b64, str)
        raw = base64.b64decode(cipher_b64)
        # C1 (64 bytes) + C3 (32 bytes) + len("hello_bistu") (11 bytes) = 107 bytes
        self.assertEqual(len(raw), 64 + 32 + 11)

    def test_encrypt_empty_inputs_raise_value_error(self) -> None:
        with self.assertRaises(ValueError):
            encrypt_sm2("", TEST_PUB_KEY)
        with self.assertRaises(ValueError):
            encrypt_sm2("password", "")

    def test_invalid_key_length_raises(self) -> None:
        with self.assertRaises(ValueError):
            encrypt_sm2("password", "YWJj")  # "abc" -> 3 bytes

    def test_round_trip_decrypts_with_private_key(self) -> None:
        # Fixed test key pair; public X starts with "04" to cover gmssl's lstrip bug.
        private_key = "3945208f7b2144b13f36e38ac6d39f95889393692860b51a42fb81ef4df7c5b8"
        decryptor = sm2.CryptSM2(private_key=private_key, public_key="", mode=1)
        public_hex = decryptor._kg(int(private_key, 16), sm2.default_ecc_table["g"])
        public_b64 = base64.b64encode(bytes.fromhex("04" + public_hex)).decode()

        cipher = base64.b64decode(encrypt_sm2("p@ssw0rd-中文", public_b64))
        self.assertEqual(decryptor.decrypt(cipher), "p@ssw0rd-中文".encode())

    def test_ephemeral_key_uses_csprng_not_random_module(self) -> None:
        with (
            patch("gmssl.func.random_hex", side_effect=AssertionError("insecure RNG used")),
            patch("grade_monitor.crypto.secrets.randbelow", wraps=__import__("secrets").randbelow) as rb,
        ):
            encrypt_sm2("hello", TEST_PUB_KEY)
        rb.assert_called_once()


if __name__ == "__main__":
    unittest.main()
