package master

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strings"

	"github.com/go-sql-driver/mysql"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	dbv1 "github.com/Roger-Rogue/ezcut-db/gen/ezcut/db/v1"
	"github.com/Roger-Rogue/ezcut-db/internal/access"
	"github.com/Roger-Rogue/ezcut-db/internal/money"
	"github.com/Roger-Rogue/ezcut-db/internal/ownercode"
	"github.com/Roger-Rogue/ezcut-db/internal/secret"
	"github.com/Roger-Rogue/ezcut-db/internal/store"
)

// จัดการลูกค้า (เว็บเจ้ามือ) ระบบเดิม master_owner_manage / owner_manage / saveOwnerManage / removeOwnerByID (อ่านล่าสุด 1 ธ.ค. 2569)
//
// เว็บใหม่ได้ค่าตั้งต้นแบบระบบเดิม: ค่าตั้ง (หน้าแทงเร็ว 100 ช่อง 20 แถวต่อคอลัมน์ ใส่รหัสผิดได้ 5 ครั้ง)
// และอัตราค่าบริการแบบ % (ระบบเดิมคัดลอก service_setting ของ owner 0: ยอดรับไว้ 0.12% สู้บน 0.06% สู้ล่าง 0.06% 6 บาท/คน)
// ต่างจากเดิม: ตรวจรหัสเว็บ (รูปแบบ, ไม่ชนชื่อหน้าของระบบ, ไม่ซ้ำ), ลบ = ปิดและซ่อน, แก้ไขไม่บังคับเปลี่ยนรหัสผ่าน

var (
	codeRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,30}$`)
	// ค่าบริการตั้งต้นของเว็บใหม่ (ระบบเดิม service_setting owner_id_fk = 0)
	defaultFee = struct{ kept, top, bottom, perUser string }{"0.12", "0.06", "0.06", "6.00"}
)

func invalid(msg string) error { return status.Error(codes.InvalidArgument, msg) }

const ownerRowSQL = `SELECT o.id, o.code, o.name, IFNULL(u.code, ''), o.credit_balance, o.is_active, u.id, u.password_enc
	FROM owners o LEFT JOIN users u ON u.id = (SELECT x.id FROM users x WHERE x.owner_id = o.id AND x.role = 'O' AND x.deleted_at IS NULL ORDER BY x.id LIMIT 1)`

func scanOwner(row interface{ Scan(...any) error }) (*dbv1.OwnerRow, sql.NullInt64, sql.NullString, error) {
	r := &dbv1.OwnerRow{Owner: &dbv1.OwnerRef{}}
	var bal string
	var uid sql.NullInt64
	var enc sql.NullString
	if err := row.Scan(&r.Owner.Id, &r.Owner.Code, &r.Owner.Name, &r.UserCode, &bal, &r.Active, &uid, &enc); err != nil {
		return nil, uid, enc, err
	}
	c, err := money.Parse(bal)
	if err != nil {
		return nil, uid, enc, err
	}
	r.CreditBalance = money.Format(c)
	return r, uid, enc, nil
}

// ListOwners เว็บทั้งหมดที่ยังไม่ถูกลบ
func (s *Service) ListOwners(ctx context.Context, req *dbv1.ListOwnersRequest) (*dbv1.ListOwnersResponse, error) {
	if err := access.Master(req.GetCaller()); err != nil {
		return nil, err
	}
	q := ownerRowSQL + ` WHERE o.deleted_at IS NULL`
	var args []any
	if v := strings.TrimSpace(req.GetName()); v != "" {
		q += ` AND o.name LIKE ?`
		args = append(args, like(v))
	}
	if v := strings.TrimSpace(req.GetCode()); v != "" {
		q += ` AND o.code LIKE ?`
		args = append(args, like(v))
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY o.name, o.id`, args...)
	if err != nil {
		return nil, s.fail("owners", err)
	}
	defer rows.Close()
	res := &dbv1.ListOwnersResponse{}
	for rows.Next() {
		r, _, _, err := scanOwner(rows)
		if err != nil {
			return nil, s.fail("owners.scan", err)
		}
		res.Owners = append(res.Owners, r)
	}
	return res, rows.Err()
}

// GetOwner รายละเอียดเว็บ
func (s *Service) GetOwner(ctx context.Context, req *dbv1.GetOwnerRequest) (*dbv1.GetOwnerResponse, error) {
	if err := access.Master(req.GetCaller()); err != nil {
		return nil, err
	}
	r, uid, enc, err := scanOwner(s.db.QueryRowContext(ctx, ownerRowSQL+` WHERE o.id = ? AND o.deleted_at IS NULL`, req.GetId()))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "ไม่พบชื่อระบบนี้")
	}
	if err != nil {
		return nil, s.fail("owner", err)
	}
	res := &dbv1.GetOwnerResponse{Row: r}
	if uid.Valid && enc.Valid && enc.String != "" {
		pw, err := s.box.Open(enc.String, secret.AAD("users", uint64(uid.Int64)))
		if err != nil {
			// รหัสผ่านแบบเก่าที่ยังไม่แปลง: ไม่แสดง ไม่ลง log ตัวรหัส
			s.log.Warn("master", "op", "owner.password", "user", uid.Int64)
		} else {
			res.Password = pw
		}
	}
	return res, nil
}

// SaveOwner เพิ่ม / แก้ไขเว็บและบัญชีเจ้าของ
func (s *Service) SaveOwner(ctx context.Context, req *dbv1.SaveOwnerRequest) (*dbv1.SaveOwnerResponse, error) {
	c := req.GetCaller()
	if err := access.Master(c); err != nil {
		return nil, err
	}
	name, code, userCode, pw := strings.TrimSpace(req.GetName()), strings.TrimSpace(req.GetCode()), strings.TrimSpace(req.GetUserCode()), req.GetPassword()
	switch {
	case name == "" || len([]rune(name)) > 100:
		return nil, invalid("กรุณากรอกชื่อระบบ (ไม่เกิน 100 ตัวอักษร)")
	case !codeRe.MatchString(code):
		return nil, invalid("ชื่อเว็บใช้ได้เฉพาะตัวอักษรภาษาอังกฤษ ตัวเลข - _ ไม่เกิน 30 ตัว")
	case ownercode.Reserved(code):
		return nil, invalid("ชื่อเว็บ " + code + " ชนกับชื่อหน้าของระบบ กรุณาใช้ชื่ออื่น")
	case !codeRe.MatchString(userCode):
		return nil, invalid("ชื่อผู้ใช้ใช้ได้เฉพาะตัวอักษรภาษาอังกฤษ ตัวเลข - _ ไม่เกิน 30 ตัว")
	case req.GetId() == 0 && pw == "":
		return nil, invalid("กรุณากรอกรหัสผ่าน")
	case len(pw) > 100 || strings.ContainsAny(pw, " \t\r\n"):
		return nil, invalid("รหัสผ่านต้องไม่มีช่องว่างและไม่เกิน 100 ตัวอักษร")
	}
	now := s.now()
	id := req.GetId()
	err := store.InTxRetry(ctx, s.db, 3, func(tx *sql.Tx) error {
		dup := func(err error) error {
			var me *mysql.MySQLError
			if errors.As(err, &me) && me.Number == 1062 {
				return status.Error(codes.AlreadyExists, "ชื่อเว็บหรือชื่อผู้ใช้นี้มีอยู่แล้ว")
			}
			return err
		}
		if req.GetId() == 0 {
			var site uint64
			if err := tx.QueryRowContext(ctx, `SELECT id FROM sites ORDER BY id LIMIT 1`).Scan(&site); err != nil {
				return err
			}
			id = s.ids.Next()
			if _, err := tx.ExecContext(ctx, `INSERT INTO owners (id, site_id, code, name, is_active, created_at, created_by_master_id) VALUES (?, ?, ?, ?, ?, ?, ?)`,
				id, site, code, name, req.GetActive(), now, c.GetId()); err != nil {
				return dup(err)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO owner_settings (owner_id, entry_rows, entry_cols, login_fail_limit) VALUES (?, 100, 20, 5)`, id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO owner_fee_settings (owner_id, mode, pct_kept, pct_betout_top, pct_betout_bottom, per_user, updated_at, updated_by_master_id)
				VALUES (?, 'percent', ?, ?, ?, ?, ?, ?)`, id, defaultFee.kept, defaultFee.top, defaultFee.bottom, defaultFee.perUser, now, c.GetId()); err != nil {
				return err
			}
			uid := s.ids.Next()
			enc, err := s.box.Seal(pw, secret.AAD("users", uid))
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO users (id, owner_id, role, code, name, password_enc, auto_accept, is_active, created_at) VALUES (?, ?, 'O', ?, ?, ?, 0, 1, ?)`,
				uid, id, userCode, userCode, enc, now)
			return dup(err)
		}
		r, err := tx.ExecContext(ctx, `UPDATE owners SET code = ?, name = ?, is_active = ?, updated_at = ?, updated_by_master_id = ? WHERE id = ? AND deleted_at IS NULL`,
			code, name, req.GetActive(), now, c.GetId(), id)
		if err != nil {
			return dup(err)
		}
		if n, _ := r.RowsAffected(); n == 0 {
			var ok bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM owners WHERE id = ? AND deleted_at IS NULL)`, id).Scan(&ok); err != nil {
				return err
			}
			if !ok {
				return status.Error(codes.NotFound, "ไม่พบชื่อระบบนี้")
			}
		}
		var uid uint64
		err = tx.QueryRowContext(ctx, `SELECT id FROM users WHERE owner_id = ? AND role = 'O' AND deleted_at IS NULL ORDER BY id LIMIT 1 FOR UPDATE`, id).Scan(&uid)
		if errors.Is(err, sql.ErrNoRows) {
			return status.Error(codes.FailedPrecondition, "เว็บนี้ไม่มีบัญชีเจ้าของ")
		}
		if err != nil {
			return err
		}
		set, args := `code = ?, login_fail_count = 0, updated_at = ?`, []any{userCode, now}
		if pw != "" {
			enc, err := s.box.Seal(pw, secret.AAD("users", uid))
			if err != nil {
				return err
			}
			set += `, password_enc = ?`
			args = append(args, enc)
		}
		_, err = tx.ExecContext(ctx, `UPDATE users SET `+set+` WHERE id = ?`, append(args, uid)...)
		return dup(err)
	})
	if err != nil {
		return nil, s.fail("owner.save", err)
	}
	return &dbv1.SaveOwnerResponse{Id: id}, nil
}

// DeleteOwner ปิดและซ่อนเว็บ (โพยและยอดเดิมยังอยู่)
func (s *Service) DeleteOwner(ctx context.Context, req *dbv1.DeleteOwnerRequest) (*dbv1.DeleteOwnerResponse, error) {
	c := req.GetCaller()
	if err := access.Master(c); err != nil {
		return nil, err
	}
	now := s.now()
	r, err := s.db.ExecContext(ctx, `UPDATE owners SET deleted_at = ?, is_active = 0, updated_at = ?, updated_by_master_id = ? WHERE id = ? AND deleted_at IS NULL`,
		now, now, c.GetId(), req.GetId())
	if err != nil {
		return nil, s.fail("owner.delete", err)
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return nil, status.Error(codes.NotFound, "ไม่พบชื่อระบบนี้")
	}
	return &dbv1.DeleteOwnerResponse{}, nil
}
