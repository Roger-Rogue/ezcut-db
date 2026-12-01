// Package credit เครดิตฝั่งเจ้าของ (ezcut.db.v1.CreditService): รายการหักเครดิต และแจ้งเติมเงิน
//
// ระบบเดิม credit_tran (v_his_lottery_prize_price + mergeAiScanCreditRows + mergeReopenCreditRows) / deposit / saveDeposit
// (อ่านล่าสุด 1 ธ.ค. 2569 commit 0dbca0c) ระบบใหม่อ่านจาก credit_ledger ที่เดียว (ทุกการเปลี่ยนเครดิตลงสมุดใน transaction เดียวกัน)
package credit

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"log/slog"
	"math/big"
	"regexp"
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
	PermLedger  = "credit_tran"
	PermDeposit = "deposit"
	// MaxTopup ยอดแจ้งเติมสูงสุดต่อครั้ง (บาท) กันพิมพ์ผิดหลัก
	MaxTopup = 10_000_000
)

var (
	errInternal = status.Error(codes.Internal, "ระบบมีปัญหา!! โปรดกลับมาใช้อีกครั้งภายหลัง")
	errHidden   = status.Error(codes.PermissionDenied, "ไม่มีสิทธิ์ทำรายการนี้")
	timeRe      = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)
)

// Service บริการเครดิต
type Service struct {
	dbv1.UnimplementedCreditServiceServer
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
	s.log.Error("credit", "op", op, "error", err.Error())
	return errInternal
}

func iso(t sql.NullTime) string {
	if !t.Valid {
		return ""
	}
	return t.Time.In(store.Bangkok).Format(time.RFC3339)
}

func fmtMoney(v sql.NullString) (string, error) {
	if !v.Valid {
		return "", nil
	}
	c, err := money.Parse(v.String)
	if err != nil {
		return "", err
	}
	return money.Format(c), nil
}

var kindOf = map[string]dbv1.CreditKind{
	"service_fee": dbv1.CreditKind_CREDIT_KIND_SERVICE_FEE, "ai_scan": dbv1.CreditKind_CREDIT_KIND_AI_SCAN, "reopen": dbv1.CreditKind_CREDIT_KIND_REOPEN,
	"adjust": dbv1.CreditKind_CREDIT_KIND_ADJUST, "refund": dbv1.CreditKind_CREDIT_KIND_REFUND,
}

// dateRange เงื่อนไขช่วงวันที่ของคอลัมน์ col (ค่าคงที่ในโค้ด) จาก YYYY-MM-DD ทั้งวัน
func dateRange(col, from, to string) (string, []any, error) {
	var q string
	var args []any
	if from != "" {
		d, err := time.ParseInLocation("2006-01-02", from, store.Bangkok)
		if err != nil {
			return "", nil, status.Error(codes.InvalidArgument, "วันที่ไม่ถูกต้อง")
		}
		q += ` AND ` + col + ` >= ?`
		args = append(args, d)
	}
	if to != "" {
		d, err := time.ParseInLocation("2006-01-02", to, store.Bangkok)
		if err != nil {
			return "", nil, status.Error(codes.InvalidArgument, "วันที่ไม่ถูกต้อง")
		}
		q += ` AND ` + col + ` < ?`
		args = append(args, d.AddDate(0, 0, 1))
	}
	return q, args, nil
}

// ListCreditLedger รายการหักเครดิต ใหม่ไปเก่า (ไม่รวมเติมเงิน ซึ่งอยู่หน้าเติมเงิน เหมือนระบบเดิม)
func (s *Service) ListCreditLedger(ctx context.Context, req *dbv1.ListCreditLedgerRequest) (*dbv1.ListCreditLedgerResponse, error) {
	c := req.GetCaller()
	if err := access.Admin(c, PermLedger); err != nil {
		return nil, err
	}
	cond, args, err := dateRange("l.created_at", req.GetFrom(), req.GetTo())
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT l.id, l.kind, l.amount, l.balance_after, l.created_at, IFNULL(l.note, ''), r.period_date,
			r.status = 'cancelled' AND r.cancelled_at IS NOT NULL AND l.created_at >= r.cancelled_at,
			f.base_kept, f.user_count, f.base_betout_top, f.base_betout_bottom
		FROM credit_ledger l
		LEFT JOIN rounds r ON r.id = l.round_id
		LEFT JOIN round_fee_charges f ON f.round_id = l.round_id AND l.kind = 'service_fee'
		WHERE l.owner_id = ? AND l.kind NOT IN ('opening', 'topup')`+cond+`
		ORDER BY l.created_at DESC, l.id DESC`, append([]any{c.GetOwnerId()}, args...)...)
	if err != nil {
		return nil, s.fail("ledger", err)
	}
	defer rows.Close()
	res := &dbv1.ListCreditLedgerResponse{}
	for rows.Next() {
		e := &dbv1.CreditEntry{}
		var kind, amount string
		var bal, kept, top, bottom sql.NullString
		var created time.Time
		var period sql.NullTime
		var cancelFee sql.NullBool
		var users sql.NullInt64
		if err := rows.Scan(&e.Id, &kind, &amount, &bal, &created, &e.Note, &period, &cancelFee, &kept, &users, &top, &bottom); err != nil {
			return nil, s.fail("ledger.scan", err)
		}
		e.Kind, e.CreatedAt, e.CancelFee, e.UserCount = kindOf[kind], created.In(store.Bangkok).Format(time.RFC3339), cancelFee.Bool, uint32(users.Int64)
		if period.Valid {
			e.PeriodDate = period.Time.Format("2006-01-02")
		}
		for _, p := range []struct {
			dst *string
			v   sql.NullString
		}{{&e.Amount, sql.NullString{String: amount, Valid: true}}, {&e.BalanceAfter, bal}, {&e.BaseKept, kept}, {&e.BaseTop, top}, {&e.BaseBottom, bottom}} {
			if *p.dst, err = fmtMoney(p.v); err != nil {
				return nil, s.fail("ledger.money", err)
			}
		}
		res.Entries = append(res.Entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, s.fail("ledger.rows", err)
	}
	var bal string
	if err := s.db.QueryRowContext(ctx, `SELECT credit_balance FROM owners WHERE id = ?`, c.GetOwnerId()).Scan(&bal); err != nil {
		return nil, s.fail("ledger.balance", err)
	}
	if res.Balance, err = fmtMoney(sql.NullString{String: bal, Valid: true}); err != nil {
		return nil, s.fail("ledger.balance", err)
	}
	return res, nil
}

// depositAllowed เว็บทดสอบไม่มีเมนูเติมเงิน (ระบบเดิม OwnerMenuPolicy ชื่อระบบ test)
func (s *Service) depositAllowed(ctx context.Context, c *dbv1.Caller) error {
	if err := access.Admin(c, PermDeposit); err != nil {
		return err
	}
	var test bool
	if err := s.db.QueryRowContext(ctx, `SELECT is_test FROM owners WHERE id = ?`, c.GetOwnerId()).Scan(&test); err != nil {
		return err
	}
	if test {
		return errHidden
	}
	return nil
}

// siteDeposit บัญชีรับโอนและยอดขั้นต่ำของเว็บ (ไม่ได้ตั้ง = ว่าง / 0)
func (s *Service) siteDeposit(ctx context.Context, ownerID uint64) (string, money.Cents, error) {
	var bank sql.NullString
	var min sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT ss.deposit_bank_text, ss.min_deposit FROM owners o JOIN site_settings ss ON ss.site_id = o.site_id WHERE o.id = ?`, ownerID).
		Scan(&bank, &min)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, nil
	}
	if err != nil {
		return "", 0, err
	}
	m := money.Cents(0)
	if min.Valid {
		if m, err = money.Parse(min.String); err != nil {
			return "", 0, err
		}
	}
	return bank.String, m, nil
}

// freeSatang เศษสตางค์ 1-99 ที่ไม่ซ้ำกับรายการรอยืนยันทั้งระบบ (ระบบเดิม DepositAmount::randomSatang) เต็มแล้วสุ่มซ้ำได้
func (s *Service) freeSatang(ctx context.Context) (uint32, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT CAST(ROUND(MOD(amount, 1) * 100) AS UNSIGNED) FROM credit_topups WHERE status = 'pending'`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	used := map[uint32]bool{}
	for rows.Next() {
		var v uint32
		if err := rows.Scan(&v); err != nil {
			return 0, err
		}
		used[v] = true
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	var free []uint32
	for i := uint32(1); i <= 99; i++ {
		if !used[i] {
			free = append(free, i)
		}
	}
	if len(free) == 0 {
		n, err := rand.Int(rand.Reader, big.NewInt(99))
		if err != nil {
			return 0, err
		}
		return uint32(n.Int64()) + 1, nil
	}
	n, err := rand.Int(rand.Reader, big.NewInt(int64(len(free))))
	if err != nil {
		return 0, err
	}
	return free[n.Int64()], nil
}

var topupStatus = map[string]dbv1.TopupStatus{
	"pending": dbv1.TopupStatus_TOPUP_STATUS_PENDING, "approved": dbv1.TopupStatus_TOPUP_STATUS_APPROVED, "cancelled": dbv1.TopupStatus_TOPUP_STATUS_CANCELLED,
}

// GetDepositPage หน้าเติมเงิน: บัญชีรับโอน ยอดขั้นต่ำ เศษสตางค์ และรายการแจ้งเติมของเว็บ ใหม่ไปเก่า
func (s *Service) GetDepositPage(ctx context.Context, req *dbv1.GetDepositPageRequest) (*dbv1.GetDepositPageResponse, error) {
	c := req.GetCaller()
	if err := s.depositAllowed(ctx, c); err != nil {
		return nil, s.fail("deposit.allowed", err)
	}
	bank, min, err := s.siteDeposit(ctx, c.GetOwnerId())
	if err != nil {
		return nil, s.fail("deposit.site", err)
	}
	res := &dbv1.GetDepositPageResponse{BankText: bank, MinDeposit: money.Format(min)}
	if res.Satang, err = s.freeSatang(ctx); err != nil {
		return nil, s.fail("deposit.satang", err)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, requested_at, transfer_date, transfer_time, IFNULL(bank_text, ''), amount, IFNULL(remark, ''), status,
			decided_at, is_direct_add
		FROM credit_topups WHERE owner_id = ? ORDER BY requested_at DESC, id DESC`, c.GetOwnerId())
	if err != nil {
		return nil, s.fail("deposit.list", err)
	}
	defer rows.Close()
	for rows.Next() {
		t := &dbv1.Topup{}
		var requested time.Time
		var date sql.NullTime
		var tm sql.NullString
		var amount, st string
		var decided sql.NullTime
		if err := rows.Scan(&t.Id, &requested, &date, &tm, &t.BankText, &amount, &t.Remark, &st, &decided, &t.Direct); err != nil {
			return nil, s.fail("deposit.scan", err)
		}
		t.RequestedAt, t.Status, t.DecidedAt = requested.In(store.Bangkok).Format(time.RFC3339), topupStatus[st], iso(decided)
		if date.Valid {
			t.TransferDate = date.Time.Format("2006-01-02")
		}
		if tm.Valid && len(tm.String) >= 5 {
			t.TransferTime = tm.String[:5]
		}
		if t.Amount, err = fmtMoney(sql.NullString{String: amount, Valid: true}); err != nil {
			return nil, s.fail("deposit.money", err)
		}
		res.Topups = append(res.Topups, t)
	}
	if err := rows.Err(); err != nil {
		return nil, s.fail("deposit.rows", err)
	}
	return res, nil
}

// RequestTopup แจ้งเติมเงิน (รอ master ยืนยัน เครดิตยังไม่เปลี่ยน)
func (s *Service) RequestTopup(ctx context.Context, req *dbv1.RequestTopupRequest) (*dbv1.RequestTopupResponse, error) {
	c := req.GetCaller()
	if err := s.depositAllowed(ctx, c); err != nil {
		return nil, s.fail("topup.allowed", err)
	}
	baht, satang := req.GetBaht(), req.GetSatang()
	date, tm, remark := strings.TrimSpace(req.GetTransferDate()), strings.TrimSpace(req.GetTransferTime()), strings.TrimSpace(req.GetRemark())
	switch {
	case baht <= 0 || baht > MaxTopup:
		return nil, status.Error(codes.InvalidArgument, "กรุณากรอกจำนวนเงินให้ถูกต้อง")
	case satang < 1 || satang > 99:
		return nil, status.Error(codes.InvalidArgument, "เศษสตางค์ไม่ถูกต้อง กรุณาโหลดหน้าใหม่")
	case tm != "" && !timeRe.MatchString(tm):
		return nil, status.Error(codes.InvalidArgument, "เวลาที่โอนไม่ถูกต้อง")
	case len([]rune(remark)) > 500:
		return nil, status.Error(codes.InvalidArgument, "หมายเหตุยาวเกินไป")
	}
	var transferDate any
	if date != "" {
		d, err := time.Parse("2006-01-02", date)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, "วันที่โอนไม่ถูกต้อง")
		}
		transferDate = d.Format("2006-01-02")
	}
	var transferTime any
	if tm != "" {
		transferTime = tm + ":00"
	}
	bank, min, err := s.siteDeposit(ctx, c.GetOwnerId())
	if err != nil {
		return nil, s.fail("topup.site", err)
	}
	// ระบบเดิมเทียบยอดบาทที่กรอก (ไม่รวมเศษสตางค์) กับขั้นต่ำ
	if baht*100 < min {
		return nil, status.Error(codes.InvalidArgument, "ต้องเติมเงินขั้นต่ำ "+strings.TrimSuffix(money.Format(min), ".00")+" บาท")
	}
	amount := money.Format(baht*100 + money.Cents(satang))
	id := s.ids.Next()
	var bankText, note any
	if bank != "" {
		bankText = bank
	}
	if remark != "" {
		note = remark
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO credit_topups (id, owner_id, amount, status, bank_text, transfer_date, transfer_time, remark, requested_at, requested_by_user_id)
		VALUES (?, ?, ?, 'pending', ?, ?, ?, ?, ?, ?)`, id, c.GetOwnerId(), amount, bankText, transferDate, transferTime, note, s.now(), c.GetId()); err != nil {
		return nil, s.fail("topup.insert", err)
	}
	return &dbv1.RequestTopupResponse{Id: id, Amount: amount}, nil
}
