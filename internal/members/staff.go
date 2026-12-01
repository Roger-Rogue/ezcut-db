package members

import (
	"context"
	"database/sql"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	dbv1 "github.com/Roger-Rogue/ezcut-db/gen/ezcut/db/v1"
	"github.com/Roger-Rogue/ezcut-db/internal/access"
	"github.com/Roger-Rogue/ezcut-db/internal/store"
)

// Staff พนักงานและสิทธิ์เมนู (ezcut.db.v1.StaffService) ใช้โค้ดจัดการบัญชีชุดเดียวกับสมาชิก ขอบเขต = บัญชีพนักงาน (A)
type Staff struct {
	dbv1.UnimplementedStaffServiceServer
	s *Service
}

// NewStaff สร้างบริการพนักงานจากบริการสมาชิก
func NewStaff(s *Service) *Staff { return &Staff{s: s} }

// ListStaff พนักงานของเว็บ (ไม่รวมบัญชีเจ้าของ) ค้นด้วยรหัส
func (t *Staff) ListStaff(ctx context.Context, req *dbv1.ListStaffRequest) (*dbv1.ListStaffResponse, error) {
	rows, err := t.s.list(ctx, staffScope, req.GetCaller(), "code", req.GetQuery())
	if err != nil {
		return nil, err
	}
	return &dbv1.ListStaffResponse{Rows: rows}, nil
}

// GetStaff รายละเอียดพนักงาน
func (t *Staff) GetStaff(ctx context.Context, req *dbv1.GetStaffRequest) (*dbv1.GetStaffResponse, error) {
	d, err := t.s.get(ctx, staffScope, req.GetCaller(), req.GetId())
	if err != nil {
		return nil, err
	}
	return &dbv1.GetStaffResponse{Staff: d}, nil
}

// NextStaffCode รหัสพนักงานถัดไป (A00001 ...)
func (t *Staff) NextStaffCode(ctx context.Context, req *dbv1.NextStaffCodeRequest) (*dbv1.NextStaffCodeResponse, error) {
	c := req.GetCaller()
	if err := access.Admin(c, PermStaff); err != nil {
		return nil, err
	}
	code, err := t.s.nextCode(ctx, c.GetOwnerId(), staffScope.prefix)
	if err != nil {
		return nil, t.s.fail("staff.nextcode", err)
	}
	return &dbv1.NextStaffCodeResponse{Code: code}, nil
}

// SaveStaff เพิ่ม / แก้ไขพนักงาน (พนักงานรับโพยอัตโนมัติเสมอ เหมือนระบบเดิม)
func (t *Staff) SaveStaff(ctx context.Context, req *dbv1.SaveStaffRequest) (*dbv1.SaveStaffResponse, error) {
	id, err := t.s.save(ctx, staffScope, req.GetCaller(), account{id: req.GetId(), code: req.GetCode(), name: req.GetName(), pw: req.GetPassword(),
		active: req.GetActive(), autoAccept: true})
	if err != nil {
		return nil, err
	}
	return &dbv1.SaveStaffResponse{Id: id}, nil
}

// DeleteStaff ปิดและซ่อนพนักงาน
func (t *Staff) DeleteStaff(ctx context.Context, req *dbv1.DeleteStaffRequest) (*dbv1.DeleteStaffResponse, error) {
	if req.GetId() == req.GetCaller().GetId() {
		return nil, status.Error(codes.FailedPrecondition, "ลบบัญชีของตัวเองไม่ได้")
	}
	if err := t.s.del(ctx, staffScope, req.GetCaller(), req.GetId()); err != nil {
		return nil, err
	}
	return &dbv1.DeleteStaffResponse{}, nil
}

// UnlockStaff ปลดล็อกการเข้าสู่ระบบ
func (t *Staff) UnlockStaff(ctx context.Context, req *dbv1.UnlockStaffRequest) (*dbv1.UnlockStaffResponse, error) {
	if err := t.s.unlock(ctx, staffScope, req.GetCaller(), req.GetId()); err != nil {
		return nil, err
	}
	return &dbv1.UnlockStaffResponse{}, nil
}

// permTarget ตรวจผู้เรียกจัดการสิทธิ์ของพนักงานคนนี้ได้ (พนักงานแก้สิทธิ์ของตัวเองไม่ได้)
func (t *Staff) permTarget(ctx context.Context, c *dbv1.Caller, id uint64) error {
	if err := access.Admin(c, PermStaff); err != nil {
		return err
	}
	if c.GetRole() == dbv1.Role_ROLE_STAFF && c.GetId() == id {
		return status.Error(codes.PermissionDenied, "แก้สิทธิ์ของตัวเองไม่ได้")
	}
	if err := t.s.exists(ctx, staffScope, c, id); err != nil {
		return t.s.fail("perm.exists", err)
	}
	return nil
}

// GetStaffPermissions เมนูของพนักงานพร้อมสิทธิ์ของคนนี้
func (t *Staff) GetStaffPermissions(ctx context.Context, req *dbv1.GetStaffPermissionsRequest) (*dbv1.GetStaffPermissionsResponse, error) {
	c := req.GetCaller()
	if err := t.permTarget(ctx, c, req.GetId()); err != nil {
		return nil, err
	}
	rows, err := t.s.db.QueryContext(ctx, `SELECT m.code, m.name, m.group_name, p.user_id IS NOT NULL FROM menus m
		LEFT JOIN staff_permissions p ON p.menu_code = m.code AND p.user_id = ?
		WHERE m.for_role = 'A' ORDER BY m.sort_order, m.code`, req.GetId())
	if err != nil {
		return nil, t.s.fail("perm.list", err)
	}
	defer rows.Close()
	res := &dbv1.GetStaffPermissionsResponse{}
	for rows.Next() {
		m := &dbv1.MenuPermission{}
		if err := rows.Scan(&m.Code, &m.Name, &m.Group, &m.Allowed); err != nil {
			return nil, t.s.fail("perm.scan", err)
		}
		res.Menus = append(res.Menus, m)
	}
	if err := rows.Err(); err != nil {
		return nil, t.s.fail("perm.rows", err)
	}
	return res, nil
}

// SaveStaffPermissions แทนที่สิทธิ์ทั้งชุด (เมนูที่ไม่ใช่ของพนักงานไม่รับ)
func (t *Staff) SaveStaffPermissions(ctx context.Context, req *dbv1.SaveStaffPermissionsRequest) (*dbv1.SaveStaffPermissionsResponse, error) {
	c := req.GetCaller()
	if err := t.permTarget(ctx, c, req.GetId()); err != nil {
		return nil, err
	}
	want := map[string]bool{}
	for _, code := range req.GetMenuCodes() {
		want[code] = true
	}
	now := t.s.now()
	err := store.InTx(ctx, t.s.db, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT code FROM menus WHERE for_role = 'A'`)
		if err != nil {
			return err
		}
		valid := map[string]bool{}
		for rows.Next() {
			var code string
			if err := rows.Scan(&code); err != nil {
				rows.Close()
				return err
			}
			valid[code] = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for code := range want {
			if !valid[code] {
				return status.Error(codes.InvalidArgument, "เมนูไม่ถูกต้อง: "+code)
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM staff_permissions WHERE user_id = ?`, req.GetId()); err != nil {
			return err
		}
		for code := range want {
			if _, err := tx.ExecContext(ctx, `INSERT INTO staff_permissions (user_id, menu_code, created_at, created_by_user_id) VALUES (?, ?, ?, ?)`,
				req.GetId(), code, now, c.GetId()); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, t.s.fail("perm.save", err)
	}
	return &dbv1.SaveStaffPermissionsResponse{}, nil
}
