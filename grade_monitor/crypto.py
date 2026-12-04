"""
国密 SM2 密码加密（与全新 SSO 前端 JS 一致）。
采用 SM2(C1C3C2) 椭圆曲线公钥密码学，密文输出为 Base64 编码。
"""

import base64
import binascii
import secrets

from gmssl import sm2, sm3


class _SecureCryptSM2(sm2.CryptSM2):
    """gmssl CryptSM2 with a CSPRNG ephemeral key and correct public-key parsing.

    gmssl 3.2.2 draws the ephemeral scalar ``k`` from ``random.choice`` (a
    non-cryptographic Mersenne Twister) and may exceed the curve order, and it
    strips the ``04`` prefix with ``str.lstrip`` which also eats leading ``0``/``4``
    digits of the X coordinate.
    """

    def __init__(self, public_key: str) -> None:
        super().__init__(private_key="", public_key=public_key, mode=1)
        self.public_key = public_key  # bypass gmssl's buggy lstrip("04")
        self._order = int(self.ecc_table["n"], 16)

    def encrypt(self, data: bytes) -> bytes | None:
        msg = data.hex()
        k = secrets.randbelow(self._order - 1) + 1  # k ∈ [1, n-1]
        c1 = self._kg(k, self.ecc_table["g"])
        xy = self._kg(k, self.public_key)
        if c1 is None or xy is None:
            return None
        x2 = xy[0 : self.para_len]
        y2 = xy[self.para_len : 2 * self.para_len]
        ml = len(msg)
        t = sm3.sm3_kdf(xy.encode("utf8"), ml / 2)
        if int(t, 16) == 0:
            return None
        c2 = f"{int(msg, 16) ^ int(t, 16):0{ml}x}"
        c3 = sm3.sm3_hash(list(bytes.fromhex(f"{x2}{msg}{y2}")))
        return bytes.fromhex(f"{c1}{c3}{c2}")


def encrypt_sm2(plaintext: str, public_key_b64: str) -> str:
    """用 SSO 返回的 SM2 公钥对密码进行加密。

    Args:
        plaintext: 待加密的明文密码。
        public_key_b64: Base64 编码的 SM2 公钥。

    Returns:
        Base64 编码的 SM2 (C1C3C2) 密文。
    """
    if not plaintext or not public_key_b64:
        raise ValueError("明文或公钥不能为空")

    try:
        raw_pub = base64.b64decode(public_key_b64, validate=True)
    except (binascii.Error, ValueError) as error:
        raise ValueError("SM2 公钥不是有效的 Base64") from error
    if len(raw_pub) == 65 and raw_pub[0] == 0x04:
        raw_pub = raw_pub[1:]
    hex_pub = raw_pub.hex()

    if len(hex_pub) != 128:
        raise ValueError(f"无效的 SM2 公钥长度: {len(hex_pub)} (应为 128 字符十六进制)")

    for _ in range(3):
        cipher_bytes = _SecureCryptSM2(hex_pub).encrypt(plaintext.encode("utf-8"))
        if cipher_bytes:
            return base64.b64encode(cipher_bytes).decode("ascii")
    raise RuntimeError("SM2 加密失败（返回空密文）")
