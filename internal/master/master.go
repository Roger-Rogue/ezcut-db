// Package master หลังบ้านรวม (ezcut.db.v1.MasterService): อัตราค่าบริการของแต่ละเว็บ และตั้งค่าทั่วไป
//
// ระบบเดิม master_service_fee (v_service_setting_pivot) / service_fee / master_setting / saveServiceSetting
// (อ่านล่าสุด 1 ธ.ค. 2569 commit 0dbca0c) ต่างจากเดิม: ตรวจค่าก่อนบันทึก (เดิมรับข้อความอะไรก็ได้) บันทึกว่าใครแก้เมื่อไร
package master

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	dbv1 "github.com/Roger-Rogue/ezcut-db/gen/ezcut/db/v1"
	"github.com/Roger-Rogue/ezcut-db/internal/access"
	"github.com/Roger-Rogue/ezcut-db/internal/ids"
	"github.com/Roger-Rogue/ezcut-db/internal/money"
	"github.com/Roger-Rogue/ezcut-db/internal/secret"
	"github.com/Roger-Rogue/ezcut-db/internal/store"
)

var errInternal = status.Error(codes.Internal, "ระบบมีปัญหา!! โปรดกลับมาใช้อีกครั้งภายหลัง")

// Service บริการหลังบ้านรวม
type Service struct {
	dbv1.UnimplementedMasterServiceServer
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
	s.log.Error("master", "op", op, "error", err.Error())
	return errInternal
}

func like(v string) string {
	return "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(v) + "%"
}

const feeCols = `o.id, o.code, o.name, IFNULL(f.mode, 'percent'), IFNULL(f.flat_per_round, 0), IFNULL(f.pct_kept, 0), IFNULL(f.pct_betout_top, 0),
	IFNULL(f.pct_betout_bottom, 0), IFNULL(f.per_user, 0)`

func scanFee(row interface{ Scan(...any) error }) (*dbv1.OwnerFee, error) {
	f := &dbv1.OwnerFee{Owner: &dbv1.OwnerRef{}}
	var mode string
	vals := make([]string, 5)
	if err := row.Scan(&f.Owner.Id, &f.Owner.Code, &f.Owner.Name, &mode, &vals[0], &vals[1], &vals[2], &vals[3], &vals[4]); err != nil {
		return nil, err
	}
	f.Mode = dbv1.FeeMode_FEE_MODE_PERCENT
	if mode == "flat" {
		f.Mode = dbv1.FeeMode_FEE_MODE_FLAT
	}
	for i, dst := range []*string{&f.FlatPerRound, &f.PctKept, &f.PctBetoutTop, &f.PctBetoutBottom, &f.PerUser} {
		c, err := money.Parse(vals[i])
		if err != nil {
			return nil, err
		}
		*dst = money.Format(c)
	}
	return f, nil
}

// ListOwnerFees อัตราค่าบริการทุกเว็บ เรียงตาม id เว็บ (ระบบเดิม owner_id_fk asc)
func (s *Service) ListOwnerFees(ctx context.Context, req *dbv1.ListOwnerFeesRequest) (*dbv1.ListOwnerFeesResponse, error) {
	if err := access.Master(req.GetCaller()); err != nil {
		return nil, err
	}
	q := `SELECT ` + feeCols + ` FROM owners o LEFT JOIN owner_fee_settings f ON f.owner_id = o.id WHERE o.deleted_at IS NULL`
	var args []any
	if v := strings.TrimSpace(req.GetName()); v != "" {
		q += ` AND o.name LIKE ?`
		args = append(args, like(v))
	}
	if v := strings.TrimSpace(req.GetCode()); v != "" {
		q += ` AND o.code LIKE ?`
		args = append(args, like(v))
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY o.id`, args...)
	if err != nil {
		return nil, s.fail("fees", err)
	}
	defer rows.Close()
	res := &dbv1.ListOwnerFeesResponse{}
	for rows.Next() {
		f, err := scanFee(rows)
		if err != nil {
			return nil, s.fail("fees.scan", err)
		}
		res.Fees = append(res.Fees, f)
	}
	return res, rows.Err()
}

// GetOwnerFee อัตราค่าบริการของเว็บเดียว
func (s *Service) GetOwnerFee(ctx context.Context, req *dbv1.GetOwnerFeeRequest) (*dbv1.GetOwnerFeeResponse, error) {
	if err := access.Master(req.GetCaller()); err != nil {
		return nil, err
	}
	f, err := scanFee(s.db.QueryRowContext(ctx, `SELECT `+feeCols+` FROM owners o LEFT JOIN owner_fee_settings f ON f.owner_id = o.id
		WHERE o.id = ? AND o.deleted_at IS NULL`, req.GetOwnerId()))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "ไม่พบชื่อระบบนี้")
	}
	if err != nil {
		return nil, s.fail("fee", err)
	}
	return &dbv1.GetOwnerFeeResponse{Fee: f}, nil
}

// rate ค่าตัวเลข ≥ 0 (pct = ไม่เกิน 100) ว่าง = 0
func rate(v, label string, pct bool) (string, error) {
	v = strings.ReplaceAll(strings.TrimSpace(v), ",", "")
	if v == "" {
		v = "0"
	}
	c, err := money.Parse(v)
	switch {
	case err != nil || c < 0:
		return "", status.Error(codes.InvalidArgument, label+" ต้องเป็นตัวเลขไม่ติดลบ")
	case pct && c > 10000:
		return "", status.Error(codes.InvalidArgument, label+" ต้องไม่เกิน 100%")
	case c > 1_000_000_000:
		return "", status.Error(codes.InvalidArgument, label+" มากเกินไป")
	}
	return money.Format(c), nil
}

// SaveOwnerFee บันทึกอัตราค่าบริการของเว็บ
func (s *Service) SaveOwnerFee(ctx context.Context, req *dbv1.SaveOwnerFeeRequest) (*dbv1.SaveOwnerFeeResponse, error) {
	c := req.GetCaller()
	if err := access.Master(c); err != nil {
		return nil, err
	}
	mode := map[dbv1.FeeMode]string{dbv1.FeeMode_FEE_MODE_FLAT: "flat", dbv1.FeeMode_FEE_MODE_PERCENT: "percent"}[req.GetMode()]
	if mode == "" {
		return nil, status.Error(codes.InvalidArgument, "กรุณาเลือกประเภทการคิดเงิน")
	}
	vals := make([]string, 5)
	for i, f := range []struct {
		v, label string
		pct      bool
	}{
		{req.GetFlatPerRound(), "อัตราค่าบริการ", false}, {req.GetPctKept(), "ยอดรวมที่รับไว้", true}, {req.GetPctBetoutTop(), "ยอดสู้บน", true},
		{req.GetPctBetoutBottom(), "ยอดสู้ล่าง", true}, {req.GetPerUser(), "จำนวนผู้ใช้งาน", false},
	} {
		v, err := rate(f.v, f.label, f.pct)
		if err != nil {
			return nil, err
		}
		vals[i] = v
	}
	var exists bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM owners WHERE id = ? AND deleted_at IS NULL)`, req.GetOwnerId()).Scan(&exists); err != nil {
		return nil, s.fail("fee.owner", err)
	}
	if !exists {
		return nil, status.Error(codes.NotFound, "ไม่พบชื่อระบบนี้")
	}
	// บันทึกเฉพาะค่าของแบบที่เลือก ค่าของอีกแบบคงเดิม (ระบบเดิมส่งเฉพาะช่องของแบบที่เลือก)
	now := s.now()
	var err error
	if mode == "flat" {
		_, err = s.db.ExecContext(ctx, `INSERT INTO owner_fee_settings (owner_id, mode, flat_per_round, updated_at, updated_by_master_id) VALUES (?, 'flat', ?, ?, ?)
			ON DUPLICATE KEY UPDATE mode = 'flat', flat_per_round = VALUES(flat_per_round), updated_at = VALUES(updated_at), updated_by_master_id = VALUES(updated_by_master_id)`,
			req.GetOwnerId(), vals[0], now, c.GetId())
	} else {
		_, err = s.db.ExecContext(ctx, `INSERT INTO owner_fee_settings (owner_id, mode, pct_kept, pct_betout_top, pct_betout_bottom, per_user, updated_at, updated_by_master_id)
			VALUES (?, 'percent', ?, ?, ?, ?, ?, ?)
			ON DUPLICATE KEY UPDATE mode = 'percent', pct_kept = VALUES(pct_kept), pct_betout_top = VALUES(pct_betout_top),
				pct_betout_bottom = VALUES(pct_betout_bottom), per_user = VALUES(per_user), updated_at = VALUES(updated_at), updated_by_master_id = VALUES(updated_by_master_id)`,
			req.GetOwnerId(), vals[1], vals[2], vals[3], vals[4], now, c.GetId())
	}
	if err != nil {
		return nil, s.fail("fee.save", err)
	}
	return &dbv1.SaveOwnerFeeResponse{}, nil
}

// site เว็บที่ตั้งค่า (0 = เว็บแรก)
func (s *Service) site(ctx context.Context, id uint64) (uint64, error) {
	if id != 0 {
		var ok bool
		if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sites WHERE id = ?)`, id).Scan(&ok); err != nil {
			return 0, err
		}
		if !ok {
			return 0, status.Error(codes.NotFound, "ไม่พบเว็บนี้")
		}
		return id, nil
	}
	err := s.db.QueryRowContext(ctx, `SELECT id FROM sites ORDER BY id LIMIT 1`).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, status.Error(codes.NotFound, "ยังไม่มีเว็บ")
	}
	return id, err
}

// GetSiteSettings ตั้งค่าทั่วไปของเว็บ
func (s *Service) GetSiteSettings(ctx context.Context, req *dbv1.GetSiteSettingsRequest) (*dbv1.GetSiteSettingsResponse, error) {
	if err := access.Master(req.GetCaller()); err != nil {
		return nil, err
	}
	id, err := s.site(ctx, req.GetSiteId())
	if err != nil {
		return nil, s.fail("site", err)
	}
	res := &dbv1.GetSiteSettingsResponse{SiteId: id, MinDeposit: "0.00"}
	var bank, min sql.NullString
	err = s.db.QueryRowContext(ctx, `SELECT deposit_bank_text, min_deposit FROM site_settings WHERE site_id = ?`, id).Scan(&bank, &min)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, s.fail("site.settings", err)
	}
	res.DepositBankText = bank.String
	if min.Valid {
		c, err := money.Parse(min.String)
		if err != nil {
			return nil, s.fail("site.min", err)
		}
		res.MinDeposit = money.Format(c)
	}
	return res, nil
}

// SaveSiteSettings บันทึกบัญชีรับโอนและยอดเติมขั้นต่ำ
func (s *Service) SaveSiteSettings(ctx context.Context, req *dbv1.SaveSiteSettingsRequest) (*dbv1.SaveSiteSettingsResponse, error) {
	c := req.GetCaller()
	if err := access.Master(c); err != nil {
		return nil, err
	}
	bank := strings.TrimSpace(req.GetDepositBankText())
	if len([]rune(bank)) > 500 {
		return nil, status.Error(codes.InvalidArgument, "ข้อความบัญชียาวเกินไป")
	}
	min, err := rate(req.GetMinDeposit(), "เติมเงินขั้นต่ำ", false)
	if err != nil {
		return nil, err
	}
	id, err := s.site(ctx, req.GetSiteId())
	if err != nil {
		return nil, s.fail("site", err)
	}
	var b any
	if bank != "" {
		b = bank
	}
	r, err := s.db.ExecContext(ctx, `UPDATE site_settings SET deposit_bank_text = ?, min_deposit = ?, updated_at = ?, updated_by_master_id = ? WHERE site_id = ?`,
		b, min, s.now(), c.GetId(), id)
	if err != nil {
		return nil, s.fail("site.save", err)
	}
	if n, _ := r.RowsAffected(); n == 0 {
		var ok bool
		if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM site_settings WHERE site_id = ?)`, id).Scan(&ok); err != nil {
			return nil, s.fail("site.check", err)
		}
		if !ok {
			return nil, status.Error(codes.FailedPrecondition, "เว็บนี้ยังไม่มีการตั้งค่า")
		}
	}
	return &dbv1.SaveSiteSettingsResponse{}, nil
}
