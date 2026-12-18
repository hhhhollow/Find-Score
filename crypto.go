package main

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"

	"github.com/emmansun/gmsm/sm2"
)

func encryptSM2(password, key string) (string, error) {
	raw, err := base64.StdEncoding.Strict().DecodeString(strings.TrimSpace(key))
	if err != nil || password == "" {
		return "", errors.New("SM2 公钥或密码无效")
	}
	if len(raw) == 64 {
		raw = append([]byte{4}, raw...)
	}
	pub, err := sm2.NewPublicKey(raw)
	if err != nil {
		return "", errors.New("无效的 SM2 公钥")
	}
	cipher, err := sm2.Encrypt(rand.Reader, pub, []byte(password), sm2.NewPlainEncrypterOpts(sm2.MarshalUncompressed, sm2.C1C3C2))
	if err != nil || len(cipher) != 97+len(password) || cipher[0] != 4 {
		return "", errors.New("SM2 加密失败")
	}
	// CAS expects X || Y || C3 || C2 without the uncompressed point marker.
	return base64.StdEncoding.EncodeToString(cipher[1:]), nil
}
