// Package ownercode กติกาของรหัสเว็บ (owners.code) ซึ่งเป็นลิงก์ล็อกอิน /{owner_code}
//
// IIS rewrite ส่ง /{owner_code} ไปหน้าล็อกอินเฉพาะเมื่อไม่มีไฟล์/โฟลเดอร์ชื่อนั้น ถ้ารหัสเว็บชนกับ path ของหน้าเว็บ
// (ezcut-frontend out/) หรือของ ezcut-core สมาชิกของเว็บนั้นจะเปิดหน้าอื่นแทนหน้าล็อกอินและเข้าระบบไม่ได้
// ตอนสร้าง/แก้เจ้าของ (หน้า master) ต้องเรียก Reserved ก่อนบันทึก
package ownercode

import "strings"

// path ชั้นบนสุดของหน้าเว็บและ ezcut-core (เพิ่มหน้าใหม่ที่ root ต้องเพิ่มที่นี่ด้วย)
var reserved = map[string]bool{
	"404": true, "index": true, "login": true, "fix_login": true, "member": true, "admin": true, "master": true,
	"ws": true, "auth": true, "healthz": true,
}

// Reserved รหัสที่ใช้เป็นรหัสเว็บไม่ได้ เทียบแบบไม่สนตัวพิมพ์ (IIS และ collation ของ owners.code ไม่สนตัวพิมพ์)
// ขึ้นต้นด้วย _ (_next, _not-found) หรือมีอักขระพิเศษของ URL / ชื่อไฟล์ ใช้ไม่ได้ทั้งหมด
func Reserved(code string) bool {
	c := strings.ToLower(strings.TrimSpace(code))
	return c == "" || reserved[c] || strings.HasPrefix(c, "_") || strings.ContainsAny(c, `./\?#%&:`)
}
