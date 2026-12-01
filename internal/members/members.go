// Package members จัดการบัญชีผู้ใช้ฝั่งเจ้าของ: สมาชิก (ezcut.db.v1.MemberService) และพนักงาน (ezcut.db.v1.StaffService)
//
// ระบบเดิม member / user + popup, getMemberDataTable / getUserDataTable / saveUser / removeUserByUserID /
// unlockLoginFailByUserID / getNextUserCodeForPrefix / user_permission (อ่านล่าสุด 1 ธ.ค. 2569 สรุปใน docs/legacy_notes.md)
// ต่างจากเดิม: จำกัดเว็บและประเภทบัญชีทุกคำสั่ง (เดิมโหมดแก้ไขเขียนทับบัญชีใดก็ได้รวมเจ้าของ) ลบ = ปิดและซ่อน (เดิมลบจริง)
package members

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	dbv1 "github.com/Roger-Rogue/ezcut-db/gen/ezcut/db/v1"
	"github.com/Roger-Rogue/ezcut-db/internal/access"
	"github.com/Roger-Rogue/ezcut-db/internal/ids"
	"github.com/Roger-Rogue/ezcut-db/internal/secret"
	"github.com/Roger-Rogue/ezcut-db/internal/store"
)

// สิทธิ์พนักงาน (menus.code ของระบบเดิม)
const (
	Perm      = "member"
	PermStaff = "user"
)

// scope ประเภทบัญชีที่หน้านั้นจัดการ (roles / prefix เป็นค่าคงที่ในโค้ด ใช้ต่อ SQL ได้)
type scope struct {
	roles   string // เงื่อนไข role ใน SQL
	perm    string
	newRole string
	prefix  string
	dup     string
	gone    string
	// agent เอเย่นต์ (สมาชิก) จัดการลูกข่ายตรงของตัวเอง: parent_id = ผู้เรียก
	agent bool
}

var (
	memberScope = scope{roles: `role IN ('M','S')`, perm: Perm, newRole: "M", prefix: "M", dup: "รหัสสมาชิกนี้มีผู้ใช้แล้ว", gone: "ไม่พบสมาชิก"}
	staffScope  = scope{roles: `role = 'A'`, perm: PermStaff, newRole: "A", prefix: "A", dup: "รหัสพนักงานนี้มีผู้ใช้แล้ว", gone: "ไม่พบพนักงาน"}
	agentScope  = scope{roles: `role = 'S'`, newRole: "S", dup: "รหัสสมาชิกนี้มีผู้ใช้แล้ว", gone: "ไม่พบสมาชิก", agent: true}
)

// allow ผู้เรียกใช้หน้านี้ได้ไหม (เอเย่นต์ = บัญชีสมาชิกเท่านั้น สมาชิกย่อยสร้างลูกข่ายต่อไม่ได้)
func (sc scope) allow(c *dbv1.Caller) error {
	if sc.agent {
		if c.GetRole() != dbv1.Role_ROLE_MEMBER {
			return access.ErrDenied
		}
		return nil
	}
	return access.Admin(c, sc.perm)
}

// cond เงื่อนไขขอบเขตต่อท้าย WHERE (ค่าคงที่ + parameter)
func (sc scope) cond(c *dbv1.Caller) (string, []any) {
	q := ` AND ` + sc.roles + ` AND deleted_at IS NULL`
	if sc.agent {
		return q + ` AND parent_id = ?`, []any{c.GetId()}
	}
	return q, nil
}

var (
	errInternal = status.Error(codes.Internal, "ระบบมีปัญหา!! โปรดกลับมาใช้อีกครั้งภายหลัง")
	codeRe      = regexp.MustCompile(`^[A-Za-z0-9_-]{1,30}$`)
)

func invalid(msg string) error { return status.Error(codes.InvalidArgument, msg) }

// Service บริการจัดการสมาชิก (StaffService ใช้ตัวเดียวกันผ่าน Staff)
type Service struct {
	dbv1.UnimplementedMemberServiceServer
	db  *sql.DB
	box *secret.Box
	ids *ids.Generator
	log *slog.Logger
	now func() time.Time
}

// New สร้างบริการ
func New(db *sql.DB, box *secret.Box, gen *ids.Generator, log *slog.Logger) *Service {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{db: db, box: box, ids: gen, log: log, now: func() time.Time { return time.Now().In(store.Bangkok) }}
}

func (s *Service) fail(op string, err error) error {
	if _, ok := status.FromError(err); ok {
		return err
	}
	s.log.Error("members", "op", op, "error", err.Error())
	return errInternal
}

func iso(t sql.NullTime) string {
	if !t.Valid {
		return ""
	}
	return t.Time.In(store.Bangkok).Format(time.RFC3339)
}

// failLimit จำนวนครั้งใส่รหัสผิดที่ล็อก (เหมือน auth: ไม่ได้ตั้ง / ≤ 0 = 5)
func (s *Service) failLimit(ctx context.Context, ownerID uint64) (int, error) {
	var n sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT login_fail_limit FROM owner_settings WHERE owner_id = ?`, ownerID).Scan(&n)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if !n.Valid || n.Int64 <= 0 {
		return 5, nil
	}
	return int(n.Int64), nil
}

func (s *Service) password(id uint64, enc sql.NullString) string {
	if !enc.Valid || enc.String == "" {
		return ""
	}
	pw, err := s.box.Open(enc.String, secret.AAD("users", id))
	if err != nil {
		// รหัสผ่านแบบเก่า (ยังไม่แปลง) หรือ key ไม่ตรง: ไม่แสดง ไม่ลง log ตัวรหัส
		s.log.Warn("members", "op", "password.open", "user", id)
		return ""
	}
	return pw
}

const userCols = `id, code, name, password_enc, is_active, auto_accept, IFNULL(remark, ''), last_login_at, role = 'S', login_fail_count, created_at`

func (s *Service) scanRow(row interface{ Scan(...any) error }, limit int) (*dbv1.MemberRow, uint32, error) {
	r := &dbv1.MemberRow{}
	var enc sql.NullString
	var last sql.NullTime
	var fails uint32
	var created sql.NullTime
	if err := row.Scan(&r.Id, &r.Code, &r.Name, &enc, &r.Active, &r.AutoAccept, &r.Remark, &last, &r.IsSub, &fails, &created); err != nil {
		return nil, 0, err
	}
	r.Password, r.LastLoginAt, r.Locked, r.CreatedAt = s.password(r.Id, enc), iso(last), int(fails) >= limit, iso(created)
	return r, fails, nil
}

// exists บัญชีนี้อยู่ในขอบเขตของหน้าและเว็บของผู้เรียก
func (s *Service) exists(ctx context.Context, sc scope, c *dbv1.Caller, id uint64) error {
	var ok bool
	cond, cargs := sc.cond(c)
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE id = ? AND owner_id = ?`+cond+`)`,
		append([]any{id, c.GetOwnerId()}, cargs...)...).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return status.Error(codes.NotFound, sc.gone)
	}
	return nil
}

func (s *Service) list(ctx context.Context, sc scope, c *dbv1.Caller, field, query string) ([]*dbv1.MemberRow, error) {
	if err := sc.allow(c); err != nil {
		return nil, err
	}
	limit, err := s.failLimit(ctx, c.GetOwnerId())
	if err != nil {
		return nil, s.fail("list.limit", err)
	}
	cond, cargs := sc.cond(c)
	q := `SELECT ` + userCols + ` FROM users WHERE owner_id = ?` + cond
	args := append([]any{c.GetOwnerId()}, cargs...)
	if v := strings.TrimSpace(query); v != "" {
		col := map[string]string{"name": "name", "code": "code", "remark": "remark"}[field]
		if col == "" {
			col = "code"
		}
		q += ` AND ` + col + ` LIKE ?` // ชื่อคอลัมน์มาจากค่าคงที่ข้างบนเท่านั้น
		args = append(args, "%"+strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(v)+"%")
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY SUBSTRING(code, 2), role, code`, args...)
	if err != nil {
		return nil, s.fail("list", err)
	}
	defer rows.Close()
	var out []*dbv1.MemberRow
	for rows.Next() {
		r, _, err := s.scanRow(rows, limit)
		if err != nil {
			return nil, s.fail("list.scan", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, s.fail("list.rows", err)
	}
	return out, nil
}

func (s *Service) get(ctx context.Context, sc scope, c *dbv1.Caller, id uint64) (*dbv1.MemberDetail, error) {
	if err := sc.allow(c); err != nil {
		return nil, err
	}
	limit, err := s.failLimit(ctx, c.GetOwnerId())
	if err != nil {
		return nil, s.fail("get.limit", err)
	}
	cond, cargs := sc.cond(c)
	row := s.db.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE id = ? AND owner_id = ?`+cond, append([]any{id, c.GetOwnerId()}, cargs...)...)
	r, fails, err := s.scanRow(row, limit)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, sc.gone)
	}
	if err != nil {
		return nil, s.fail("get", err)
	}
	d := &dbv1.MemberDetail{Row: r, LoginFailCount: fails}
	var created, updated sql.NullTime
	var cby, uby, ip sql.NullString
	if err := s.db.QueryRowContext(ctx, `SELECT u.created_at, cu.name, u.updated_at, uu.name, u.last_login_ip FROM users u
		LEFT JOIN users cu ON cu.id = u.created_by_user_id LEFT JOIN users uu ON uu.id = u.updated_by_user_id WHERE u.id = ?`, r.Id).
		Scan(&created, &cby, &updated, &uby, &ip); err != nil {
		return nil, s.fail("get.detail", err)
	}
	d.CreatedAt, d.CreatedBy, d.UpdatedAt, d.UpdatedBy, d.LastLoginIp = iso(created), cby.String, iso(updated), uby.String, ip.String
	return d, nil
}

// nextCode รหัสถัดไป prefix + 5 หลัก (ระบบเดิม getNextUserCodeForPrefix นับรหัสที่ถูกลบด้วย)
func (s *Service) nextCode(ctx context.Context, ownerID uint64, prefix string) (string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT code FROM users WHERE owner_id = ? AND code LIKE ?`, ownerID, prefix+"%")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	max := 0
	for rows.Next() {
		var code string
		if err := rows.Scan(&code); err != nil {
			return "", err
		}
		if n, err := strconv.Atoi(code[1:]); err == nil && n > max {
			max = n
		}
	}
	return fmt.Sprintf("%s%05d", prefix, max+1), rows.Err()
}

type account struct {
	id                     uint64
	code, name, pw, remark string
	active, autoAccept     bool
}

func (s *Service) save(ctx context.Context, sc scope, c *dbv1.Caller, a account) (uint64, error) {
	if err := sc.allow(c); err != nil {
		return 0, err
	}
	a.name, a.remark = strings.TrimSpace(a.name), strings.TrimSpace(a.remark)
	switch {
	case a.name == "" || len([]rune(a.name)) > 100:
		return 0, invalid("กรุณากรอกชื่อผู้ใช้ (ไม่เกิน 100 ตัวอักษร)")
	case len([]rune(a.remark)) > 500:
		return 0, invalid("หมายเหตุยาวเกินไป")
	case len(a.pw) > 100 || strings.ContainsAny(a.pw, " \t\r\n"):
		return 0, invalid("รหัสผ่านต้องไม่มีช่องว่างและไม่เกิน 100 ตัวอักษร")
	}
	now := s.now()
	if a.id == 0 {
		code := strings.TrimSpace(a.code)
		if !codeRe.MatchString(code) {
			return 0, invalid("รหัสใช้ได้เฉพาะตัวอักษรภาษาอังกฤษ ตัวเลข - _ ไม่เกิน 30 ตัว")
		}
		if a.pw == "" {
			return 0, invalid("กรุณากรอกรหัสผ่าน")
		}
		id := s.ids.Next()
		enc, err := s.box.Seal(a.pw, secret.AAD("users", id))
		if err != nil {
			return 0, s.fail("save.seal", err)
		}
		var parent any
		if sc.agent {
			parent = c.GetId()
		}
		_, err = s.db.ExecContext(ctx, `INSERT INTO users (id, owner_id, role, code, name, password_enc, parent_id, auto_accept, is_active, remark, created_at, created_by_user_id)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, id, c.GetOwnerId(), sc.newRole, code, a.name, enc, parent, a.autoAccept, a.active, nullable(a.remark), now, c.GetId())
		var me *mysql.MySQLError
		if errors.As(err, &me) && me.Number == 1062 {
			return 0, status.Error(codes.AlreadyExists, sc.dup)
		}
		if err != nil {
			return 0, s.fail("save.insert", err)
		}
		return id, nil
	}
	if err := s.exists(ctx, sc, c, a.id); err != nil {
		return 0, s.fail("save.exists", err)
	}
	var setPw string
	args := []any{a.name, a.autoAccept, a.active, nullable(a.remark), now, c.GetId()}
	if a.pw != "" {
		enc, err := s.box.Seal(a.pw, secret.AAD("users", a.id))
		if err != nil {
			return 0, s.fail("save.seal", err)
		}
		setPw = `, password_enc = ?`
		args = append(args, enc)
	}
	cond, cargs := sc.cond(c)
	args = append(append(args, a.id, c.GetOwnerId()), cargs...)
	if _, err := s.db.ExecContext(ctx, `UPDATE users SET name = ?, auto_accept = ?, is_active = ?, remark = ?, updated_at = ?, updated_by_user_id = ?`+setPw+`
		WHERE id = ? AND owner_id = ?`+cond, args...); err != nil {
		return 0, s.fail("save.update", err)
	}
	return a.id, nil
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// del ปิดและซ่อนบัญชี (session ของคนนั้นจบเองเมื่อตรวจครั้งถัดไป) โพยและยอดเดิมยังอยู่
func (s *Service) del(ctx context.Context, sc scope, c *dbv1.Caller, id uint64) error {
	if err := sc.allow(c); err != nil {
		return err
	}
	now := s.now()
	cond, cargs := sc.cond(c)
	res, err := s.db.ExecContext(ctx, `UPDATE users SET deleted_at = ?, is_active = 0, updated_at = ?, updated_by_user_id = ?
		WHERE id = ? AND owner_id = ?`+cond, append([]any{now, now, c.GetId(), id, c.GetOwnerId()}, cargs...)...)
	if err != nil {
		return s.fail("delete", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return status.Error(codes.NotFound, sc.gone)
	}
	return nil
}

func (s *Service) unlock(ctx context.Context, sc scope, c *dbv1.Caller, id uint64) error {
	if err := sc.allow(c); err != nil {
		return err
	}
	if err := s.exists(ctx, sc, c, id); err != nil {
		return s.fail("unlock.exists", err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE users SET login_fail_count = 0 WHERE id = ?`, id); err != nil {
		return s.fail("unlock", err)
	}
	return nil
}

// ------------------------------------------------------------------ MemberService

// ListMembers สมาชิกและสมาชิกย่อยของเว็บ (รวมที่ปิดใช้งาน) สมาชิกย่อยตามหลังเอเย่นต์
func (s *Service) ListMembers(ctx context.Context, req *dbv1.ListMembersRequest) (*dbv1.ListMembersResponse, error) {
	rows, err := s.list(ctx, memberScope, req.GetCaller(), req.GetField(), req.GetQuery())
	if err != nil {
		return nil, err
	}
	return &dbv1.ListMembersResponse{Rows: rows}, nil
}

// GetMember รายละเอียดสมาชิก 1 คน
func (s *Service) GetMember(ctx context.Context, req *dbv1.GetMemberRequest) (*dbv1.GetMemberResponse, error) {
	d, err := s.get(ctx, memberScope, req.GetCaller(), req.GetId())
	if err != nil {
		return nil, err
	}
	return &dbv1.GetMemberResponse{Member: d}, nil
}

// NextMemberCode รหัสถัดไปของ prefix (ค่าเริ่มต้น M)
func (s *Service) NextMemberCode(ctx context.Context, req *dbv1.NextMemberCodeRequest) (*dbv1.NextMemberCodeResponse, error) {
	c := req.GetCaller()
	if err := access.Admin(c, Perm); err != nil {
		return nil, err
	}
	prefix := strings.ToUpper(strings.TrimSpace(req.GetPrefix()))
	if prefix == "" {
		prefix = memberScope.prefix
	}
	if len(prefix) != 1 || prefix[0] < 'A' || prefix[0] > 'Z' {
		return nil, invalid("ตัวขึ้นต้นรหัสไม่ถูกต้อง")
	}
	code, err := s.nextCode(ctx, c.GetOwnerId(), prefix)
	if err != nil {
		return nil, s.fail("nextcode", err)
	}
	return &dbv1.NextMemberCodeResponse{Code: code}, nil
}

// SaveMember เพิ่ม / แก้ไขสมาชิก
func (s *Service) SaveMember(ctx context.Context, req *dbv1.SaveMemberRequest) (*dbv1.SaveMemberResponse, error) {
	id, err := s.save(ctx, memberScope, req.GetCaller(), account{id: req.GetId(), code: req.GetCode(), name: req.GetName(), pw: req.GetPassword(),
		remark: req.GetRemark(), active: req.GetActive(), autoAccept: req.GetAutoAccept()})
	if err != nil {
		return nil, err
	}
	return &dbv1.SaveMemberResponse{Id: id}, nil
}

// DeleteMember ปิดและซ่อนสมาชิก
func (s *Service) DeleteMember(ctx context.Context, req *dbv1.DeleteMemberRequest) (*dbv1.DeleteMemberResponse, error) {
	if err := s.del(ctx, memberScope, req.GetCaller(), req.GetId()); err != nil {
		return nil, err
	}
	return &dbv1.DeleteMemberResponse{}, nil
}

// UnlockMember ปลดล็อกการเข้าสู่ระบบ
func (s *Service) UnlockMember(ctx context.Context, req *dbv1.UnlockMemberRequest) (*dbv1.UnlockMemberResponse, error) {
	if err := s.unlock(ctx, memberScope, req.GetCaller(), req.GetId()); err != nil {
		return nil, err
	}
	return &dbv1.UnlockMemberResponse{}, nil
}
