package credit

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	dbv1 "github.com/Roger-Rogue/ezcut-db/gen/ezcut/db/v1"
	"github.com/Roger-Rogue/ezcut-db/internal/access"
	"github.com/Roger-Rogue/ezcut-db/internal/money"
	"github.com/Roger-Rogue/ezcut-db/internal/store"
)

// งานเครดิตของ master (ระบบเดิม master_credit / updateCredit / updateCreditPrice / master_credit_add อ่านล่าสุด 1 ธ.ค. 2569)
// ต่างจากเดิม: ทุกการเพิ่มเครดิตลง credit_ledger ใน transaction เดียวกัน (เดิมแก้ owners.credit_remaining อย่างเดียว)

var errDecided = status.Error(codes.FailedPrecondition, "รายการนี้ถูกยืนยันหรือยกเลิกไปแล้ว")

func parseAmount(v string) (money.Cents, error) {
	c, err := money.Parse(strings.ReplaceAll(strings.TrimSpace(v), ",", ""))
	if err != nil || c <= 0 || c > MaxTopup*100 {
		return 0, status.Error(codes.InvalidArgument, "กรุณากรอกจำนวนเงินให้ถูกต้อง")
	}
	return c, nil
}

// ListTopups รายการแจ้งเติมทุกเว็บ ใหม่ไปเก่า
func (s *Service) ListTopups(ctx context.Context, req *dbv1.ListTopupsRequest) (*dbv1.ListTopupsResponse, error) {
	if err := access.Master(req.GetCaller()); err != nil {
		return nil, err
	}
	cond, args, err := dateRange("t.requested_at", req.GetFrom(), req.GetTo())
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT t.id, t.requested_at, t.transfer_date, t.transfer_time, IFNULL(t.bank_text, ''), t.amount, IFNULL(t.remark, ''),
			t.status, t.decided_at, t.is_direct_add, o.id, o.code, o.name
		FROM credit_topups t JOIN owners o ON o.id = t.owner_id WHERE 1 = 1`+cond+` ORDER BY t.requested_at DESC, t.id DESC`, args...)
	if err != nil {
		return nil, s.fail("topups", err)
	}
	defer rows.Close()
	res := &dbv1.ListTopupsResponse{}
	var approved, real money.Cents
	for rows.Next() {
		t := &dbv1.Topup{}
		o := &dbv1.OwnerRef{}
		var requested time.Time
		var date sql.NullTime
		var tm sql.NullString
		var amount, st string
		var decided sql.NullTime
		if err := rows.Scan(&t.Id, &requested, &date, &tm, &t.BankText, &amount, &t.Remark, &st, &decided, &t.Direct, &o.Id, &o.Code, &o.Name); err != nil {
			return nil, s.fail("topups.scan", err)
		}
		t.RequestedAt, t.Status, t.DecidedAt = requested.In(store.Bangkok).Format(time.RFC3339), topupStatus[st], iso(decided)
		if date.Valid {
			t.TransferDate = date.Time.Format("2006-01-02")
		}
		if tm.Valid && len(tm.String) >= 5 {
			t.TransferTime = tm.String[:5]
		}
		c, err := money.Parse(amount)
		if err != nil {
			return nil, s.fail("topups.money", err)
		}
		t.Amount = money.Format(c)
		if st == "approved" {
			approved += c
			if !t.Direct {
				real += c
			}
		}
		res.Topups = append(res.Topups, &dbv1.MasterTopup{Topup: t, Owner: o})
	}
	if err := rows.Err(); err != nil {
		return nil, s.fail("topups.rows", err)
	}
	res.TotalApproved, res.TotalReal = money.Format(approved), money.Format(real)
	orows, err := s.db.QueryContext(ctx, `SELECT id, code, name FROM owners WHERE deleted_at IS NULL ORDER BY name, id`)
	if err != nil {
		return nil, s.fail("topups.owners", err)
	}
	defer orows.Close()
	for orows.Next() {
		o := &dbv1.OwnerRef{}
		if err := orows.Scan(&o.Id, &o.Code, &o.Name); err != nil {
			return nil, s.fail("topups.owners", err)
		}
		res.Owners = append(res.Owners, o)
	}
	return res, orows.Err()
}

// addBalance บวกเครดิตของเว็บ (ล็อกแถวเจ้าของ) และลง credit_ledger คืนยอดคงเหลือใหม่
func (s *Service) addBalance(ctx context.Context, tx *sql.Tx, ownerID uint64, amount money.Cents, topupID, masterID uint64, note string, now time.Time) (money.Cents, error) {
	var bal string
	err := tx.QueryRowContext(ctx, `SELECT credit_balance FROM owners WHERE id = ? AND deleted_at IS NULL FOR UPDATE`, ownerID).Scan(&bal)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, status.Error(codes.NotFound, "ไม่พบชื่อระบบนี้")
	}
	if err != nil {
		return 0, err
	}
	cur, err := money.Parse(bal)
	if err != nil {
		return 0, err
	}
	after := cur + amount
	if _, err := tx.ExecContext(ctx, `UPDATE owners SET credit_balance = ? WHERE id = ?`, money.Format(after), ownerID); err != nil {
		return 0, err
	}
	var n any
	if note != "" {
		n = note
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO credit_ledger (id, owner_id, kind, amount, balance_after, topup_id, note, created_at, created_by_master_id)
		VALUES (?, ?, 'topup', ?, ?, ?, ?, ?, ?)`, s.ids.Next(), ownerID, money.Format(amount), money.Format(after), topupID, n, now, masterID); err != nil {
		return 0, err
	}
	return after, nil
}

// DecideTopup ยืนยัน / ยกเลิกรายการแจ้งเติม (ล็อกรายการก่อน กดซ้ำหรือพร้อมกันเพิ่มเครดิตได้ครั้งเดียว)
func (s *Service) DecideTopup(ctx context.Context, req *dbv1.DecideTopupRequest) (*dbv1.DecideTopupResponse, error) {
	c := req.GetCaller()
	if err := access.Master(c); err != nil {
		return nil, err
	}
	now := s.now()
	res := &dbv1.DecideTopupResponse{}
	err := store.InTxRetry(ctx, s.db, 3, func(tx *sql.Tx) error {
		var ownerID uint64
		var st, amount string
		err := tx.QueryRowContext(ctx, `SELECT owner_id, status, amount FROM credit_topups WHERE id = ? FOR UPDATE`, req.GetId()).Scan(&ownerID, &st, &amount)
		if errors.Is(err, sql.ErrNoRows) {
			return status.Error(codes.NotFound, "ไม่พบรายการนี้")
		}
		if err != nil {
			return err
		}
		if st != "pending" {
			return errDecided
		}
		next := "cancelled"
		if req.GetApprove() {
			next = "approved"
		}
		if _, err := tx.ExecContext(ctx, `UPDATE credit_topups SET status = ?, decided_at = ?, decided_by_master_id = ? WHERE id = ?`, next, now, c.GetId(), req.GetId()); err != nil {
			return err
		}
		if !req.GetApprove() {
			return nil
		}
		a, err := money.Parse(amount)
		if err != nil {
			return err
		}
		after, err := s.addBalance(ctx, tx, ownerID, a, req.GetId(), c.GetId(), "", now)
		if err != nil {
			return err
		}
		res.Balance = money.Format(after)
		return nil
	})
	if err != nil {
		return nil, s.fail("decide", err)
	}
	return res, nil
}

// UpdateTopupAmount แก้ยอดของรายการที่ยังรอยืนยัน (ยอดที่ยืนยันแล้วเข้าเครดิตไปแล้ว)
func (s *Service) UpdateTopupAmount(ctx context.Context, req *dbv1.UpdateTopupAmountRequest) (*dbv1.UpdateTopupAmountResponse, error) {
	if err := access.Master(req.GetCaller()); err != nil {
		return nil, err
	}
	a, err := parseAmount(req.GetAmount())
	if err != nil {
		return nil, err
	}
	r, err := s.db.ExecContext(ctx, `UPDATE credit_topups SET amount = ? WHERE id = ? AND status = 'pending'`, money.Format(a), req.GetId())
	if err != nil {
		return nil, s.fail("amount", err)
	}
	if n, _ := r.RowsAffected(); n == 0 {
		// ยอดเท่าเดิมก็ได้ 0 แถว: ตรวจว่ายังรอยืนยันอยู่ไหม
		var st string
		err := s.db.QueryRowContext(ctx, `SELECT status FROM credit_topups WHERE id = ?`, req.GetId()).Scan(&st)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && st != "pending") {
			return nil, status.Error(codes.FailedPrecondition, "แก้ไขได้เฉพาะรายการที่ยังไม่ยืนยัน")
		}
		if err != nil {
			return nil, s.fail("amount.check", err)
		}
	}
	return &dbv1.UpdateTopupAmountResponse{}, nil
}

// AddCredit master เพิ่มเครดิตให้เว็บโดยตรง
func (s *Service) AddCredit(ctx context.Context, req *dbv1.AddCreditRequest) (*dbv1.AddCreditResponse, error) {
	c := req.GetCaller()
	if err := access.Master(c); err != nil {
		return nil, err
	}
	a, err := parseAmount(req.GetAmount())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "กรุณาเลือกชื่อระบบและกรอกจำนวนเงินให้ถูกต้อง")
	}
	remark := strings.TrimSpace(req.GetRemark())
	if len([]rune(remark)) > 250 {
		return nil, status.Error(codes.InvalidArgument, "หมายเหตุยาวเกิน 250 ตัวอักษร")
	}
	if req.GetOwnerId() == 0 {
		return nil, status.Error(codes.InvalidArgument, "กรุณาเลือกชื่อระบบและกรอกจำนวนเงินให้ถูกต้อง")
	}
	now := s.now()
	id := s.ids.Next()
	res := &dbv1.AddCreditResponse{Id: id}
	err = store.InTxRetry(ctx, s.db, 3, func(tx *sql.Tx) error {
		after, err := s.addBalance(ctx, tx, req.GetOwnerId(), a, id, c.GetId(), remark, now)
		if err != nil {
			return err
		}
		var n any
		if remark != "" {
			n = remark
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO credit_topups (id, owner_id, amount, status, is_direct_add, transfer_date, transfer_time, remark,
			requested_at, decided_at, decided_by_master_id) VALUES (?, ?, ?, 'approved', 1, ?, ?, ?, ?, ?, ?)`,
			id, req.GetOwnerId(), money.Format(a), now.Format("2006-01-02"), now.Format("15:04:05"), n, now, now, c.GetId()); err != nil {
			return err
		}
		res.Balance = money.Format(after)
		return nil
	})
	if err != nil {
		return nil, s.fail("add", err)
	}
	return res, nil
}
