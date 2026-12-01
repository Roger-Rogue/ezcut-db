// Package access ตรวจสิทธิ์จาก Caller ที่ core ส่งมา (core ตรวจ session แล้ว ที่นี่ตรวจว่าทำงานนี้ได้ไหม)
package access

import (
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	dbv1 "github.com/Roger-Rogue/ezcut-db/gen/ezcut/db/v1"
)

// PermSummary สิทธิ์พนักงานของหน้าดูเลขทั้งหมดและคิวโพย (menus.code ของระบบเดิม lottery_summary)
const PermSummary = "lottery_summary"

// ErrDenied ไม่มีสิทธิ์
var ErrDenied = status.Error(codes.PermissionDenied, "ไม่มีสิทธิ์ทำรายการนี้")

// Has เจ้าของได้ทุกสิทธิ์ พนักงานต้องมี menus.code นี้ (หรือ "*")
func Has(c *dbv1.Caller, perm string) bool {
	if c.GetRole() == dbv1.Role_ROLE_OWNER {
		return true
	}
	if c.GetRole() != dbv1.Role_ROLE_STAFF {
		return false
	}
	for _, p := range c.GetPermissions() {
		if p == "*" || p == perm {
			return true
		}
	}
	return false
}

// Admin งานฝั่งเจ้าของ: เจ้าของ หรือพนักงานที่มีสิทธิ์ perm ของเว็บนี้
func Admin(c *dbv1.Caller, perm string) error {
	if c.GetOwnerId() == 0 || !Has(c, perm) {
		return ErrDenied
	}
	return nil
}

// Master งานหลังบ้านรวม (master) ผู้เรียกต้องเป็นบัญชี master (ไม่ผูกเว็บ)
func Master(c *dbv1.Caller) error {
	if c.GetRole() != dbv1.Role_ROLE_MASTER || c.GetId() == 0 {
		return ErrDenied
	}
	return nil
}
