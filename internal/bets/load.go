package bets

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	dbv1 "github.com/Roger-Rogue/ezcut-db/gen/ezcut/db/v1"
	"github.com/Roger-Rogue/ezcut-db/internal/money"
	"github.com/Roger-Rogue/ezcut-db/internal/roles"
)

// Querier sql.DB หรือ sql.Tx
type Querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// ------------------------------------------------------------------ error

func reasoned(code codes.Code, reason, msg string) error {
	st, err := status.New(code, msg).WithDetails(&errdetails.ErrorInfo{Reason: reason, Domain: "ezcut-db"})
	if err != nil {
		return status.Error(code, msg)
	}
	return st.Err()
}

var (
	errForbidden    = status.Error(codes.PermissionDenied, "ไม่มีสิทธิ์แทงโพยให้สมาชิกคนนี้")
	errPickMember   = status.Error(codes.InvalidArgument, "กรุณาเลือกสมาชิก")
	errNoRound      = reasoned(codes.FailedPrecondition, "ROUND_CLOSED", "ไม่มีหวยเปิดอยู่")
	errNoRate       = reasoned(codes.FailedPrecondition, "NO_PAYOUT_RATE", "ยังไม่ได้ตั้งอัตราจ่าย กรุณาติดต่อเจ้ามือ")
	errRejected     = reasoned(codes.FailedPrecondition, "LINES_REJECTED", "มียอดแทงที่เต็มแล้ว กรุณากดคำนวณใหม่")
	errNoneAccepted = reasoned(codes.FailedPrecondition, "NO_ACCEPTED_LINES", "ไม่มีรายการที่รับได้")
	errInternal     = status.Error(codes.Internal, "ระบบมีปัญหา!! โปรดกลับมาใช้อีกครั้งภายหลัง")
)

func roundClosed(msg string) error { return reasoned(codes.FailedPrecondition, "ROUND_CLOSED", msg) }

// ------------------------------------------------------------------ ผู้เรียก / สมาชิก

func isMemberRole(r dbv1.Role) bool {
	return r == dbv1.Role_ROLE_MEMBER || r == dbv1.Role_ROLE_SUB_MEMBER
}

func hasPerm(c *dbv1.Caller, code string) bool {
	if c.GetRole() == dbv1.Role_ROLE_OWNER {
		return true
	}
	for _, p := range c.GetPermissions() {
		if p == "*" || p == code {
			return true
		}
	}
	return false
}

// PermBet สิทธิ์พนักงานที่แทงโพยให้สมาชิกได้ (menus.code ของหน้าแทงโพยฝั่งเจ้าของ)
const PermBet = "ticket_add_dealer"

type member struct {
	ID         uint64
	Role       string
	Code, Name string
	ParentID   sql.NullInt64
	RateSetID  sql.NullInt64
	AutoAccept bool
}

func (m *member) ref() *dbv1.MemberRef { return &dbv1.MemberRef{Id: m.ID, Code: m.Code, Name: m.Name} }

func loadMember(ctx context.Context, q Querier, ownerID, id uint64) (*member, error) {
	var m member
	err := q.QueryRowContext(ctx, `
		SELECT id, role, code, name, parent_id, current_rate_set_id, auto_accept
		FROM users WHERE id = ? AND owner_id = ? AND deleted_at IS NULL`, id, ownerID).
		Scan(&m.ID, &m.Role, &m.Code, &m.Name, &m.ParentID, &m.RateSetID, &m.AutoAccept)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &m, err
}

// target สมาชิกที่ผู้เรียกแทงให้ (memberID = 0 คือตัวเอง)
func target(ctx context.Context, q Querier, c *dbv1.Caller, memberID uint64) (*member, error) {
	role := c.GetRole()
	if memberID == 0 {
		if !isMemberRole(role) {
			return nil, errPickMember
		}
		memberID = c.GetId()
	}
	if role == dbv1.Role_ROLE_STAFF && !hasPerm(c, PermBet) {
		return nil, errForbidden
	}
	m, err := loadMember(ctx, q, c.GetOwnerId(), memberID)
	if err != nil {
		return nil, err
	}
	if m == nil || !roles.IsMember(m.Role) {
		return nil, errForbidden
	}
	switch role {
	case dbv1.Role_ROLE_MEMBER:
		if m.ID != c.GetId() && (!m.ParentID.Valid || uint64(m.ParentID.Int64) != c.GetId()) {
			return nil, errForbidden
		}
	case dbv1.Role_ROLE_SUB_MEMBER:
		if m.ID != c.GetId() {
			return nil, errForbidden
		}
	}
	return m, nil
}

// selectable สมาชิกที่ผู้เรียกเลือกแทงให้ได้
func selectable(ctx context.Context, q Querier, c *dbv1.Caller) ([]*dbv1.MemberRef, error) {
	var rows *sql.Rows
	var err error
	switch c.GetRole() {
	case dbv1.Role_ROLE_OWNER, dbv1.Role_ROLE_STAFF:
		rows, err = q.QueryContext(ctx, `SELECT id, code, name FROM users
			WHERE owner_id = ? AND role IN ('M','S') AND deleted_at IS NULL ORDER BY code, id`, c.GetOwnerId())
	case dbv1.Role_ROLE_MEMBER:
		rows, err = q.QueryContext(ctx, `SELECT id, code, name FROM users
			WHERE owner_id = ? AND (id = ? OR parent_id = ?) AND deleted_at IS NULL ORDER BY id <> ?, code, id`,
			c.GetOwnerId(), c.GetId(), c.GetId(), c.GetId())
	default:
		rows, err = q.QueryContext(ctx, `SELECT id, code, name FROM users WHERE owner_id = ? AND id = ? AND deleted_at IS NULL`, c.GetOwnerId(), c.GetId())
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*dbv1.MemberRef
	for rows.Next() {
		r := &dbv1.MemberRef{}
		if err := rows.Scan(&r.Id, &r.Code, &r.Name); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ------------------------------------------------------------------ ราคา

func loadRates(ctx context.Context, q Querier, rateSetID sql.NullInt64) (map[uint8]Rate, error) {
	if !rateSetID.Valid {
		return nil, nil
	}
	rows, err := q.QueryContext(ctx, `SELECT bet_type_id, pay_rate, discount_pct FROM rate_set_items WHERE rate_set_id = ?`, rateSetID.Int64)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[uint8]Rate{}
	for rows.Next() {
		var bt uint8
		var pay, disc string
		if err := rows.Scan(&bt, &pay, &disc); err != nil {
			return nil, err
		}
		p, err1 := money.Parse(pay)
		d, err2 := money.Parse(disc)
		if err1 != nil || err2 != nil {
			return nil, fmt.Errorf("rate_set_items %d/%d: %v %v", rateSetID.Int64, bt, err1, err2)
		}
		out[bt] = Rate{Pay: p, Discount: d}
	}
	return out, rows.Err()
}

func rateVersion(m *member, parentSet sql.NullInt64) string {
	if !m.RateSetID.Valid {
		return ""
	}
	v := strconv.FormatInt(m.RateSetID.Int64, 10)
	if parentSet.Valid {
		v += ":" + strconv.FormatInt(parentSet.Int64, 10)
	}
	return v
}

// parentRateSet ชุดราคาปัจจุบันของเอเย่นต์ (เฉพาะสมาชิกย่อย)
func parentRateSet(ctx context.Context, q Querier, m *member) (sql.NullInt64, error) {
	var set sql.NullInt64
	if m.Role != roles.SubMember || !m.ParentID.Valid {
		return set, nil
	}
	err := q.QueryRowContext(ctx, `SELECT current_rate_set_id FROM users WHERE id = ?`, m.ParentID.Int64).Scan(&set)
	if errors.Is(err, sql.ErrNoRows) {
		return sql.NullInt64{}, nil
	}
	return set, err
}

// ------------------------------------------------------------------ เลขอั้น / เลขเต็ม

func normalize(bt uint8, n string) string {
	if isTod(bt) {
		b := []byte(n)
		sort.Slice(b, func(i, j int) bool { return b[i] < b[j] })
		return string(b)
	}
	return n
}

type limitRow struct {
	Key   Key
	Kind  string
	Pct   sql.NullString
	Price sql.NullString
}

func loadLimits(ctx context.Context, q Querier, roundID uint64) (Limits, []limitRow, string, error) {
	lim := Limits{Reduced: map[Key]Reduced{}, Closed: map[Key]bool{}, Watch: map[Key]bool{}}
	rows, err := q.QueryContext(ctx, `SELECT bet_type_id, number, kind, pay_pct, pay_rate, created_at
		FROM round_number_limits WHERE round_id = ? ORDER BY bet_type_id, kind, number`, roundID)
	if err != nil {
		return lim, nil, "", err
	}
	defer rows.Close()
	var list []limitRow
	var latest int64
	for rows.Next() {
		var r limitRow
		var created sql.NullTime
		if err := rows.Scan(&r.Key.BetType, &r.Key.Number, &r.Kind, &r.Pct, &r.Price, &created); err != nil {
			return lim, nil, "", err
		}
		r.Key.Number = normalize(r.Key.BetType, r.Key.Number)
		if created.Valid && created.Time.UnixMilli() > latest {
			latest = created.Time.UnixMilli()
		}
		switch r.Kind {
		case "closed":
			lim.Closed[r.Key] = true
		case "watch":
			lim.Watch[r.Key] = true
		case "reduced":
			red := Reduced{Pct: 5000} // ไม่ได้ตั้ง % ใช้ 50% เหมือนตอนย้ายข้อมูล
			if r.Price.Valid {
				p, err := money.Parse(r.Price.String)
				if err != nil {
					return lim, nil, "", err
				}
				red = Reduced{Price: p, Fixed: true}
			} else if r.Pct.Valid {
				p, err := money.Parse(r.Pct.String)
				if err != nil {
					return lim, nil, "", err
				}
				red = Reduced{Pct: p}
			}
			if _, dup := lim.Reduced[r.Key]; !dup {
				lim.Reduced[r.Key] = red
			}
		}
		list = append(list, r)
	}
	// ชุดเลขอั้นเปลี่ยน = จำนวนแถวหรือเวลาแก้ล่าสุดเปลี่ยน
	return lim, list, fmt.Sprintf("%d.%d", len(list), latest), rows.Err()
}

// ------------------------------------------------------------------ เพดาน / ยอดรวม / ค่าตั้ง

func loadCaps(ctx context.Context, q Querier, ownerID uint64) (map[uint8]money.Cents, error) {
	rows, err := q.QueryContext(ctx, `SELECT bet_type_id, max_per_number FROM owner_bet_caps WHERE owner_id = ?`, ownerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[uint8]money.Cents{}
	for rows.Next() {
		var bt uint8
		var v string
		if err := rows.Scan(&bt, &v); err != nil {
			return nil, err
		}
		c, err := money.Parse(v)
		if err != nil {
			return nil, err
		}
		out[bt] = c
	}
	return out, rows.Err()
}

type settings struct {
	BetClosed     bool // พนักงานแทงเลขเต็มได้
	AutoAccept    bool // รับโพยสมาชิกอัตโนมัติ
	QuickCells    uint32
	QuickRowsPerC uint32
}

func loadSettings(ctx context.Context, q Querier, ownerID uint64) (settings, error) {
	s := settings{BetClosed: true, QuickCells: 100, QuickRowsPerC: 20}
	err := q.QueryRowContext(ctx, `SELECT staff_can_bet_closed, auto_accept_members, entry_rows, entry_cols FROM owner_settings WHERE owner_id = ?`, ownerID).
		Scan(&s.BetClosed, &s.AutoAccept, &s.QuickCells, &s.QuickRowsPerC)
	if errors.Is(err, sql.ErrNoRows) {
		return s, nil
	}
	return s, err
}

// loadUsed ยอดที่รับไว้แล้ว (รับแล้ว + รอยืนยัน) ของเลขที่ระบุ ในงวด
//
// แยก query ตามประเภท: round_id = ? AND bet_type_id = ? AND number IN (...) ใช้ primary key แบบระบุแถวตรงตัวเสมอ
// (แบบเดิม (bet_type_id, number) IN (...) เกิน ~60 เลข optimizer อ่านทั้งงวด FOR UPDATE จึงล็อกแถวทั้งงวดและ deadlock
// ตอนบันทึกพร้อมกัน พบตอนทดสอบ 30 พ.ย. 2569) keys ต้องเรียงตาม sortedKeys เพื่อล็อกตามลำดับเดียวกันทุก transaction
func loadUsed(ctx context.Context, q Querier, roundID uint64, keys []Key, forUpdate bool) (map[Key]money.Cents, error) {
	out := map[Key]money.Cents{}
	for start := 0; start < len(keys); {
		bt := keys[start].BetType
		end := start
		for end < len(keys) && keys[end].BetType == bt && end-start < 500 {
			end++
		}
		args := []any{roundID, bt}
		marks := strings.Repeat(",?", end-start)[1:]
		for _, k := range keys[start:end] {
			args = append(args, k.Number)
		}
		start = end
		qs := `SELECT bet_type_id, number, accepted_amount + pending_amount FROM round_number_totals
			WHERE round_id = ? AND bet_type_id = ? AND number IN (` + marks + `) ORDER BY number`
		if forUpdate {
			qs += ` FOR UPDATE`
		}
		rows, err := q.QueryContext(ctx, qs, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var k Key
			var v string
			if err := rows.Scan(&k.BetType, &k.Number, &v); err != nil {
				rows.Close()
				return nil, err
			}
			c, err := money.Parse(v)
			if err != nil {
				rows.Close()
				return nil, err
			}
			out[k] = c
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// sortedKeys เลขที่ไม่ซ้ำ เรียงตามคีย์ของตาราง (ล็อกแถวตามลำดับนี้เสมอ ไม่เกิด deadlock)
func sortedKeys(lines []Line) []Key {
	seen := map[Key]bool{}
	var keys []Key
	for _, l := range lines {
		if !seen[l.Key] {
			seen[l.Key] = true
			keys = append(keys, l.Key)
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].BetType != keys[j].BetType {
			return keys[i].BetType < keys[j].BetType
		}
		return keys[i].Number < keys[j].Number
	})
	return keys
}

// ------------------------------------------------------------------ ตรวจรายการ

// MaxLines รายการต่อโพยสูงสุด
const MaxLines = 2000

func validateLines(in []*dbv1.BetLine) ([]Line, error) {
	if len(in) == 0 {
		return nil, status.Error(codes.InvalidArgument, "ยังไม่มีรายการแทง")
	}
	if len(in) > MaxLines {
		return nil, status.Error(codes.InvalidArgument, fmt.Sprintf("แทงได้ไม่เกิน %d รายการต่อโพย", MaxLines))
	}
	out := make([]Line, len(in))
	for i, l := range in {
		bt := l.GetBetType()
		if bt < 1 || bt > 10 {
			return nil, status.Error(codes.InvalidArgument, fmt.Sprintf("ช่องที่ %d: ประเภทไม่ถูกต้อง", l.GetRow()+1))
		}
		n := l.GetNumber()
		if len(n) != digits[bt] || strings.Trim(n, "0123456789") != "" {
			return nil, status.Error(codes.InvalidArgument, fmt.Sprintf("ช่องที่ %d: เลข %s ของ %s ต้องเป็นตัวเลข %d หลัก", l.GetRow()+1, n, typeName[bt], digits[bt]))
		}
		if l.GetAmount() < 0 || l.GetAmount() > maxAmountBaht {
			return nil, status.Error(codes.InvalidArgument, fmt.Sprintf("ช่องที่ %d: ยอดไม่ถูกต้อง", l.GetRow()+1))
		}
		out[i] = Line{Row: l.GetRow(), Key: Key{BetType: uint8(bt), Number: normalize(uint8(bt), n)}, Amount: l.GetAmount()}
	}
	return out, nil
}
