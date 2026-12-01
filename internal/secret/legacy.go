package secret

import (
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"strings"
	"unicode/utf8"
)

// ใช้ตอนแปลงรหัสผ่านที่ย้ายมาจากระบบเดิมเท่านั้น (ezcut-db passwords convert) หลังแปลงครบไม่มีที่อื่นใช้
// ระบบเดิม: openssl_public_encrypt ค่าเริ่มต้น (RSA PKCS#1 v1.5) แล้ว base64 (app/Support/Security.php)

// ParseLegacyRSAKey อ่าน private key ของระบบเดิม รองรับ PEM แบบ PKCS#1 / PKCS#8
// และค่าที่คัดลอกมาจาก .env ที่ขึ้นบรรทัดเป็น \n ตัวอักษร
func ParseLegacyRSAKey(data []byte) (*rsa.PrivateKey, error) {
	text := strings.ReplaceAll(strings.Trim(strings.TrimSpace(string(data)), `"'`), `\n`, "\n")
	block, _ := pem.Decode([]byte(text))
	if block == nil {
		return nil, errors.New("ไม่พบ PEM private key ในไฟล์")
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, errors.New("อ่าน private key ไม่ได้ (รองรับ RSA PKCS#1 / PKCS#8)")
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("private key ไม่ใช่ RSA")
	}
	return rk, nil
}

// DecryptLegacy ถอดรหัสผ่านที่ระบบเดิมเข้ารหัสไว้
func DecryptLegacy(key *rsa.PrivateKey, b64 string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return "", ErrDecrypt
	}
	//nolint:staticcheck // ระบบเดิมใช้ PKCS#1 v1.5 ใช้แค่ถอดค่าที่ย้ายมาครั้งเดียว ไม่ได้เข้ารหัสใหม่แบบนี้
	plain, err := rsa.DecryptPKCS1v15(nil, key, raw)
	if err != nil || len(plain) == 0 || !utf8.Valid(plain) {
		return "", ErrDecrypt
	}
	return string(plain), nil
}
