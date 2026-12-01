// Package roles ค่า role ในฐานข้อมูลเป็นตัวอักษรเดียว (users.role, menus.for_role, announcements.show_to
// migration 0003/0004) และการแปลงเป็น Role ของ API
package roles

import dbv1 "github.com/Roger-Rogue/ezcut-db/gen/ezcut/db/v1"

// ค่าใน users.role
const (
	Owner     = "O" // เจ้าของ
	Staff     = "A" // พนักงาน
	Member    = "M" // สมาชิก
	SubMember = "S" // สมาชิกย่อย
)

var toProto = map[string]dbv1.Role{
	Owner: dbv1.Role_ROLE_OWNER, Staff: dbv1.Role_ROLE_STAFF, Member: dbv1.Role_ROLE_MEMBER, SubMember: dbv1.Role_ROLE_SUB_MEMBER,
}

// Proto Role ของ API (ค่าที่ไม่รู้จัก = ROLE_UNSPECIFIED)
func Proto(r string) dbv1.Role {
	return toProto[r]
}

// IsMember สมาชิกหรือสมาชิกย่อย (ฝั่งที่เจ้าของปิดการใช้งานได้)
func IsMember(r string) bool {
	return r == Member || r == SubMember
}
