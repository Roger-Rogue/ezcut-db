// Package secret เข้ารหัสรหัสผ่านแบบถอดกลับได้ (เจ้าของและ master ต้องดูรหัสผ่านได้ ตัดสินใจข้อ 2)
//
// รูปแบบที่เก็บใน password_enc: base64(key id 1 ไบต์ | nonce 12 ไบต์ | ciphertext + tag 16 ไบต์)
// AES-256-GCM โดยผูกค่ากับแถวด้วย AAD "ตาราง:id" ค่าที่ย้ายไปใส่แถวอื่นจึงถอดไม่ได้
// key 32 ไบต์อยู่ใน env EZCUT_DB_PASSWORD_KEY (base64) ไม่อยู่ใน DB
package secret

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"unicode/utf8"
)

// KeyID เลขของ key ปัจจุบัน (เปลี่ยน key ในอนาคตให้เพิ่มเลขและถอดของเก่าด้วย key เดิม)
const KeyID byte = 1

const keySize = 32

// MaxPasswordBytes รหัสผ่านยาวสุดที่รับ (password_enc VARCHAR(512) พอเหลือเฟือ)
const MaxPasswordBytes = 200

// ErrDecrypt ถอดไม่ได้: key ผิด ค่าถูกแก้ หรือค่าไม่ใช่ของแถวนี้
var ErrDecrypt = errors.New("ถอดรหัสผ่านไม่ได้")

// Box เข้ารหัส/ถอดรหัสรหัสผ่าน
type Box struct {
	aead cipher.AEAD
}

// GenerateKey สร้าง key ใหม่แบบสุ่ม (base64 สำหรับใส่ EZCUT_DB_PASSWORD_KEY)
func GenerateKey() string {
	k := make([]byte, keySize)
	if _, err := rand.Read(k); err != nil {
		panic(err) // crypto/rand ไม่ควรล้ม
	}
	return base64.StdEncoding.EncodeToString(k)
}

// NewBox สร้าง Box จาก key แบบ base64
func NewBox(keyB64 string) (*Box, error) {
	key, err := base64.StdEncoding.DecodeString(keyB64)
	if err != nil || len(key) != keySize {
		return nil, fmt.Errorf("EZCUT_DB_PASSWORD_KEY ต้องเป็น base64 ของ %d ไบต์ (สร้างด้วย ezcut-db keygen)", keySize)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Box{aead: aead}, nil
}

// AAD ค่าที่ผูกรหัสผ่านไว้กับแถว
func AAD(table string, id uint64) []byte {
	return []byte(table + ":" + strconv.FormatUint(id, 10))
}

// Seal เข้ารหัสรหัสผ่านของแถว
func (b *Box) Seal(plain string, aad []byte) (string, error) {
	if plain == "" || len(plain) > MaxPasswordBytes || !utf8.ValidString(plain) {
		return "", errors.New("รหัสผ่านต้องไม่ว่าง ไม่เกิน 200 ไบต์ และเป็นข้อความ UTF-8")
	}
	nonce := make([]byte, b.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	out := make([]byte, 0, 1+len(nonce)+len(plain)+b.aead.Overhead())
	out = append(out, KeyID)
	out = append(out, nonce...)
	out = b.aead.Seal(out, nonce, []byte(plain), aad)
	return base64.StdEncoding.EncodeToString(out), nil
}

// Open ถอดรหัสผ่านของแถว
func (b *Box) Open(enc string, aad []byte) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(enc)
	ns := b.aead.NonceSize()
	if err != nil || len(raw) < 1+ns+b.aead.Overhead() || raw[0] != KeyID {
		return "", ErrDecrypt
	}
	plain, err := b.aead.Open(nil, raw[1:1+ns], raw[1+ns:], aad)
	if err != nil {
		return "", ErrDecrypt
	}
	return string(plain), nil
}

// Equal เทียบรหัสผ่านแบบตรงทุกตัวอักษรและใช้เวลาเท่ากัน (ระบบเดิมใช้ == ของ PHP บางรหัสผ่านผ่านทั้งที่ไม่ตรง)
func Equal(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
