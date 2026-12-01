// Package settings ค่าตั้งระดับเว็บของเจ้าของ (ezcut.db.v1.SettingsService) และตัวช่วยบันทึกชุดราคา
//
// ระบบเดิม member_setting / saveSystemSettings, lotto_maxbet / saveLotteryPriceFull, lotto_fight_price / savePayoutRate
// (อ่านล่าสุด 1 ธ.ค. 2569 สรุปใน docs/legacy_notes.md)
package settings

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	dbv1 "github.com/Roger-Rogue/ezcut-db/gen/ezcut/db/v1"
	"github.com/Roger-Rogue/ezcut-db/internal/access"
	"github.com/Roger-Rogue/ezcut-db/internal/ids"
	"github.com/Roger-Rogue/ezcut-db/internal/money"
	"github.com/Roger-Rogue/ezcut-db/internal/store"
)

// สิทธิ์พนักงาน (menus.code ของระบบเดิม)
const (
	PermSettings   = "member_setting"
	PermCaps       = "lotto_maxbet"
	PermFightRates = "lotto_fight_price"
)

const betTypes = 10

var errInternal = status.Error(codes.Internal, "ระบบมีปัญหา!! โปรดกลับมาใช้อีกครั้งภายหลัง")

func invalid(msg string) error { return status.Error(codes.InvalidArgument, msg) }

// Service บริการค่าตั้ง
type Service struct {
	dbv1.UnimplementedSettingsServiceServer
	db  *sql.DB
	ids *ids.Generator
	log *slog.Logger
	now func() time.Time
}

// New สร้างบริการ
func New(db *sql.DB, gen *ids.Generator, log *slog.Logger) *Service {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{db: db, ids: gen, log: log, now: func() time.Time { return time.Now().In(store.Bangkok) }}
}

func (s *Service) fail(op string, err error) error {
	if _, ok := status.FromError(err); ok {
		return err
	}
	s.log.Error("settings", "op", op, "error", err.Error())
	return errInternal
}

// ------------------------------------------------------------------ ค่าตั้ง

// ค่าเริ่มต้นเมื่อเจ้าของยังไม่มีแถว (ตรงกับ bets.loadSettings และค่าเริ่มต้นของระบบเดิม)
var defaults = &dbv1.OwnerSettings{MembersEnabled: true, StaffCanBetFull: true, EntryCells: 100, EntryRowsPerColumn: 20, LoginFailLimit: 5}

// GetOwnerSettings ค่าตั้งของเว็บ
func (s *Service) GetOwnerSettings(ctx context.Context, req *dbv1.GetOwnerSettingsRequest) (*dbv1.GetOwnerSettingsResponse, error) {
	c := req.GetCaller()
	if err := access.Admin(c, PermSettings); err != nil {
		return nil, err
	}
	st := &dbv1.OwnerSettings{}
	err := s.db.QueryRowContext(ctx, `SELECT members_enabled, staff_can_bet_closed, auto_accept_members, entry_rows, entry_cols, login_fail_limit
		FROM owner_settings WHERE owner_id = ?`, c.GetOwnerId()).
		Scan(&st.MembersEnabled, &st.StaffCanBetFull, &st.AutoAcceptMembers, &st.EntryCells, &st.EntryRowsPerColumn, &st.LoginFailLimit)
	if errors.Is(err, sql.ErrNoRows) {
		st = defaults
	} else if err != nil {
		return nil, s.fail("settings.get", err)
	}
	return &dbv1.GetOwnerSettingsResponse{Settings: st}, nil
}

// SaveOwnerSettings บันทึกค่าตั้งของเว็บ
func (s *Service) SaveOwnerSettings(ctx context.Context, req *dbv1.SaveOwnerSettingsRequest) (*dbv1.SaveOwnerSettingsResponse, error) {
	c := req.GetCaller()
	if err := access.Admin(c, PermSettings); err != nil {
		return nil, err
	}
	st := req.GetSettings()
	switch {
	case st == nil:
		return nil, invalid("ไม่มีค่าตั้ง")
	case st.GetLoginFailLimit() < 1 || st.GetLoginFailLimit() > 100:
		// ระบบเดิม: ใส่ 0 แล้วทุกคนเข้าระบบไม่ได้
		return nil, invalid("ห้ามใส่ 0 ช่องจำนวนครั้งที่ใส่รหัสผิดได้ ต้องเป็นตัวเลขตั้งแต่ 1 ขึ้นไป")
	case st.GetEntryCells() < 1 || st.GetEntryCells() > 1000:
		return nil, invalid("จำนวนช่องแทงโพยต้องอยู่ระหว่าง 1 ถึง 1000")
	case st.GetEntryRowsPerColumn() < 1 || st.GetEntryRowsPerColumn() > 1000:
		// ระบบเดิม: 0 ทำให้หน้าแทงโพยหารด้วยศูนย์
		return nil, invalid("จำนวนช่องต่อแถวต้องอยู่ระหว่าง 1 ถึง 1000")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO owner_settings (owner_id, members_enabled, staff_can_bet_closed, auto_accept_members, entry_rows, entry_cols,
			login_fail_limit, updated_at, updated_by_user_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON DUPLICATE KEY UPDATE members_enabled = VALUES(members_enabled), staff_can_bet_closed = VALUES(staff_can_bet_closed),
			auto_accept_members = VALUES(auto_accept_members), entry_rows = VALUES(entry_rows), entry_cols = VALUES(entry_cols),
			login_fail_limit = VALUES(login_fail_limit), updated_at = VALUES(updated_at), updated_by_user_id = VALUES(updated_by_user_id)`,
		c.GetOwnerId(), st.GetMembersEnabled(), st.GetStaffCanBetFull(), st.GetAutoAcceptMembers(), st.GetEntryCells(), st.GetEntryRowsPerColumn(),
		st.GetLoginFailLimit(), s.now(), c.GetId())
	if err != nil {
		return nil, s.fail("settings.save", err)
	}
	return &dbv1.SaveOwnerSettingsResponse{}, nil
}

// ------------------------------------------------------------------ ยอดอั้น

// GetCaps ยอดแทงสูงสุดต่อเลข
func (s *Service) GetCaps(ctx context.Context, req *dbv1.GetCapsRequest) (*dbv1.GetCapsResponse, error) {
	c := req.GetCaller()
	if err := access.Admin(c, PermCaps); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT bet_type_id, max_per_number FROM owner_bet_caps WHERE owner_id = ?`, c.GetOwnerId())
	if err != nil {
		return nil, s.fail("caps.get", err)
	}
	defer rows.Close()
	byType := map[uint32]string{}
	for rows.Next() {
		var bt uint32
		var v string
		if err := rows.Scan(&bt, &v); err != nil {
			return nil, s.fail("caps.scan", err)
		}
		cv, _ := money.Parse(v)
		byType[bt] = money.Format(cv)
	}
	if err := rows.Err(); err != nil {
		return nil, s.fail("caps.rows", err)
	}
	res := &dbv1.GetCapsResponse{}
	for bt := uint32(1); bt <= betTypes; bt++ {
		res.Caps = append(res.Caps, &dbv1.BetCap{BetType: bt, Max: byType[bt]})
	}
	return res, nil
}

// SaveCaps บันทึกยอดอั้นทั้งชุด (ประเภทที่ว่าง = ไม่จำกัด)
func (s *Service) SaveCaps(ctx context.Context, req *dbv1.SaveCapsRequest) (*dbv1.SaveCapsResponse, error) {
	c := req.GetCaller()
	if err := access.Admin(c, PermCaps); err != nil {
		return nil, err
	}
	vals := map[uint32]money.Cents{}
	for _, cp := range req.GetCaps() {
		if cp.GetBetType() < 1 || cp.GetBetType() > betTypes {
			return nil, invalid("ประเภทไม่ถูกต้อง")
		}
		v := strings.TrimSpace(cp.GetMax())
		if v == "" {
			continue
		}
		m, err := money.Parse(v)
		if err != nil || m < 0 || m > 999_999_999_999 {
			return nil, invalid("ยอดแทงสูงสุดไม่ถูกต้อง")
		}
		vals[cp.GetBetType()] = m
	}
	now := s.now()
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM owner_bet_caps WHERE owner_id = ?`, c.GetOwnerId()); err != nil {
			return err
		}
		for bt := uint32(1); bt <= betTypes; bt++ {
			m, ok := vals[bt]
			if !ok {
				continue
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO owner_bet_caps (owner_id, bet_type_id, max_per_number, updated_at, updated_by_user_id) VALUES (?, ?, ?, ?, ?)`,
				c.GetOwnerId(), bt, money.Format(m), now, c.GetId()); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, s.fail("caps.save", err)
	}
	return &dbv1.SaveCapsResponse{}, nil
}

// ------------------------------------------------------------------ ชุดราคา (ใช้ร่วมกับราคาสมาชิก / เจ้ามือ)

// Rate ราคาจ่ายและส่วนลด% (สตางค์ / % × 100)
type Rate struct{ Pay, Discount money.Cents }

// ParseRates ตรวจราคาจากหน้าเว็บ ราคาจ่าย ≥ 0, ส่วนลด 0-100 ประเภทที่ไม่ส่งมา = 0 (เหมือนระบบเดิม)
func ParseRates(in []*dbv1.PayoutRate) (map[uint8]Rate, error) {
	out := map[uint8]Rate{}
	for bt := uint8(1); bt <= betTypes; bt++ {
		out[bt] = Rate{}
	}
	for _, r := range in {
		bt := r.GetBetType()
		if bt < 1 || bt > betTypes {
			return nil, invalid("ประเภทไม่ถูกต้อง")
		}
		var rt Rate
		var err error
		if p := strings.TrimSpace(r.GetPay()); p != "" {
			if rt.Pay, err = money.Parse(p); err != nil || rt.Pay < 0 || rt.Pay > 9_999_999_999 {
				return nil, invalid(fmt.Sprintf("ราคาจ่ายของประเภทที่ %d ไม่ถูกต้อง", bt))
			}
		}
		if d := strings.TrimSpace(r.GetDiscountPct()); d != "" {
			if rt.Discount, err = money.Parse(d); err != nil || rt.Discount < 0 || rt.Discount > 100_00 {
				return nil, invalid(fmt.Sprintf("ส่วนลดของประเภทที่ %d ต้องอยู่ระหว่าง 0 ถึง 100", bt))
			}
		}
		out[uint8(bt)] = rt
	}
	return out, nil
}

// LoadRates ชุดราคาเป็น PayoutRate ครบ 10 ประเภท (ไม่มีชุด/ไม่มีประเภท = 0)
func LoadRates(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, setID sql.NullInt64) ([]*dbv1.PayoutRate, error) {
	byType := map[uint32]*dbv1.PayoutRate{}
	if setID.Valid {
		rows, err := q.QueryContext(ctx, `SELECT bet_type_id, pay_rate, discount_pct FROM rate_set_items WHERE rate_set_id = ?`, setID.Int64)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var bt uint32
			var pay, disc string
			if err := rows.Scan(&bt, &pay, &disc); err != nil {
				return nil, err
			}
			p, _ := money.Parse(pay)
			d, _ := money.Parse(disc)
			byType[bt] = &dbv1.PayoutRate{BetType: bt, Pay: money.Format(p), DiscountPct: money.Format(d)}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	out := make([]*dbv1.PayoutRate, 0, betTypes)
	for bt := uint32(1); bt <= betTypes; bt++ {
		r := byType[bt]
		if r == nil {
			r = &dbv1.PayoutRate{BetType: bt, Pay: "0.00", DiscountPct: "0.00"}
		}
		out = append(out, r)
	}
	return out, nil
}

// SaveUserRates สร้างชุดราคาใหม่ให้ผู้ใช้แล้วตั้งเป็นชุดปัจจุบัน (โพยเก่าอ้างชุดเดิมไว้ ราคาย้อนหลังไม่เปลี่ยน)
func SaveUserRates(ctx context.Context, tx *sql.Tx, gen *ids.Generator, ownerID, userID, by uint64, rates map[uint8]Rate, now time.Time) error {
	id := gen.Next()
	if _, err := tx.ExecContext(ctx, `INSERT INTO rate_sets (id, owner_id, user_id, created_at, created_by_user_id) VALUES (?, ?, ?, ?, ?)`,
		id, ownerID, userID, now, by); err != nil {
		return err
	}
	args := make([]any, 0, betTypes*4)
	for bt := uint8(1); bt <= betTypes; bt++ {
		r := rates[bt]
		args = append(args, id, bt, money.Format(r.Pay), money.Format(r.Discount))
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO rate_set_items (rate_set_id, bet_type_id, pay_rate, discount_pct) VALUES `+
		strings.Repeat(",(?,?,?,?)", betTypes)[1:], args...); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE users SET current_rate_set_id = ? WHERE id = ? AND owner_id = ?`, id, userID, ownerID)
	return err
}

// ownerUser บัญชีเจ้าของของเว็บ (ราคาตั้งสู้)
func ownerUser(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, ownerID uint64) (uint64, sql.NullInt64, error) {
	var id uint64
	var set sql.NullInt64
	err := q.QueryRowContext(ctx, `SELECT id, current_rate_set_id FROM users WHERE owner_id = ? AND role = 'O' AND deleted_at IS NULL ORDER BY id LIMIT 1`, ownerID).
		Scan(&id, &set)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, set, status.Error(codes.FailedPrecondition, "ไม่พบบัญชีเจ้าของของเว็บนี้")
	}
	return id, set, err
}

// GetFightRates ราคาตั้งสู้
func (s *Service) GetFightRates(ctx context.Context, req *dbv1.GetFightRatesRequest) (*dbv1.GetFightRatesResponse, error) {
	c := req.GetCaller()
	if err := access.Admin(c, PermFightRates); err != nil {
		return nil, err
	}
	_, set, err := ownerUser(ctx, s.db, c.GetOwnerId())
	if err != nil {
		return nil, s.fail("fight.owner", err)
	}
	rates, err := LoadRates(ctx, s.db, set)
	if err != nil {
		return nil, s.fail("fight.rates", err)
	}
	return &dbv1.GetFightRatesResponse{Rates: rates}, nil
}

// SaveFightRates บันทึกราคาตั้งสู้เป็นชุดใหม่
func (s *Service) SaveFightRates(ctx context.Context, req *dbv1.SaveFightRatesRequest) (*dbv1.SaveFightRatesResponse, error) {
	c := req.GetCaller()
	if err := access.Admin(c, PermFightRates); err != nil {
		return nil, err
	}
	rates, err := ParseRates(req.GetRates())
	if err != nil {
		return nil, err
	}
	err = store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		uid, _, err := ownerUser(ctx, tx, c.GetOwnerId())
		if err != nil {
			return err
		}
		return SaveUserRates(ctx, tx, s.ids, c.GetOwnerId(), uid, c.GetId(), rates, s.now())
	})
	if err != nil {
		return nil, s.fail("fight.save", err)
	}
	return &dbv1.SaveFightRatesResponse{}, nil
}
