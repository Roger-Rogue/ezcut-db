package master

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	dbv1 "github.com/Roger-Rogue/ezcut-db/gen/ezcut/db/v1"
	"github.com/Roger-Rogue/ezcut-db/internal/access"
	"github.com/Roger-Rogue/ezcut-db/internal/money"
	"github.com/Roger-Rogue/ezcut-db/internal/roundadmin"
	"github.com/Roger-Rogue/ezcut-db/internal/store"
)

// รายงานของ master (ระบบเดิม master_summary_report / master_summary_totals / master_summary_his_report อ่านล่าสุด 1 ธ.ค. 2569)
// ต่างจากเดิม: อัตราค่าบริการคิดด้วยสูตรเดียวกับตอนตรวจหวย (เดิมหน้านี้คิดแบบ % เสมอแม้เว็บเหมาจ่าย)

var roundStatusOf = map[string]dbv1.RoundStatus{
	"open": dbv1.RoundStatus_ROUND_STATUS_OPEN, "closed": dbv1.RoundStatus_ROUND_STATUS_CLOSED,
	"checked": dbv1.RoundStatus_ROUND_STATUS_CHECKED, "cancelled": dbv1.RoundStatus_ROUND_STATUS_CANCELLED,
}

func cents(v string) (money.Cents, error) { return money.Parse(v) }

// SummaryReport งวดล่าสุดของแต่ละเว็บ (งวดปัจจุบัน ไม่มีก็งวดล่าสุดที่เปิด)
func (s *Service) SummaryReport(ctx context.Context, req *dbv1.SummaryReportRequest) (*dbv1.SummaryReportResponse, error) {
	if err := access.Master(req.GetCaller()); err != nil {
		return nil, err
	}
	q := `SELECT o.id, o.code, o.name, o.credit_balance, r.id, r.period_date, r.status
		FROM owners o JOIN rounds r ON r.id = COALESCE(o.current_round_id, (SELECT x.id FROM rounds x WHERE x.owner_id = o.id ORDER BY x.created_at DESC, x.id DESC LIMIT 1))
		WHERE o.deleted_at IS NULL`
	var args []any
	if v := strings.TrimSpace(req.GetName()); v != "" {
		q += ` AND o.name LIKE ?`
		args = append(args, like(v))
	}
	if v := strings.TrimSpace(req.GetCode()); v != "" {
		q += ` AND o.code LIKE ?`
		args = append(args, like(v))
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY r.period_date DESC, r.created_at DESC, r.id DESC`, args...)
	if err != nil {
		return nil, s.fail("report", err)
	}
	type base struct {
		row     *dbv1.SummaryReportRow
		ownerID uint64
	}
	var list []base
	for rows.Next() {
		r := &dbv1.SummaryReportRow{Owner: &dbv1.OwnerRef{}}
		var bal, st string
		var period time.Time
		if err := rows.Scan(&r.Owner.Id, &r.Owner.Code, &r.Owner.Name, &bal, &r.RoundId, &period, &st); err != nil {
			rows.Close()
			return nil, s.fail("report.scan", err)
		}
		c, err := cents(bal)
		if err != nil {
			rows.Close()
			return nil, s.fail("report.balance", err)
		}
		r.CreditBalance, r.PeriodDate, r.Status = money.Format(c), period.Format("2006-01-02"), roundStatusOf[st]
		list = append(list, base{r, r.Owner.Id})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, s.fail("report.rows", err)
	}
	res := &dbv1.SummaryReportResponse{}
	for _, b := range list {
		if err := s.fillReport(ctx, b.ownerID, b.row); err != nil {
			return nil, s.fail("report.fill", err)
		}
		res.Rows = append(res.Rows, b.row)
	}
	return res, nil
}

// fillReport ยอดของงวด: ฐาน/ค่าบริการ (สูตรตรวจหวย) ยอดแทงหัก % รับไว้สุทธิ และเครดิตที่หักจริง
func (s *Service) fillReport(ctx context.Context, ownerID uint64, r *dbv1.SummaryReportRow) error {
	f, err := roundadmin.EstimateFee(ctx, s.db, ownerID, r.RoundId)
	if err != nil {
		return err
	}
	r.Kept, r.BetoutTop, r.BetoutBottom, r.Users, r.Fee = money.Format(f.Kept), money.Format(f.Top), money.Format(f.Bottom), uint32(f.Users), money.Format(f.Total)
	var net, win, bnet, bwin, paid string
	if err := s.db.QueryRowContext(ctx, `SELECT
			COALESCE(SUM(amount_effective - IFNULL(parent_discount_amount, discount_amount)), 0),
			COALESCE(SUM(IF(is_win = 1, IFNULL(parent_payout_if_win, payout_if_win), 0)), 0)
		FROM ticket_lines WHERE round_id = ? AND status IN ('accepted','edited')`, r.RoundId).Scan(&net, &win); err != nil {
		return err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(l.amount - IFNULL(l.discount_amount, 0)), 0), COALESCE(SUM(IF(l.is_win = 1, IFNULL(l.payout_if_win, 0), 0)), 0)
		FROM betout_lines l JOIN betouts b ON b.id = l.betout_id WHERE b.round_id = ? AND b.status = 'sent'`, r.RoundId).Scan(&bnet, &bwin); err != nil {
		return err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(-SUM(amount), 0) FROM credit_ledger WHERE round_id = ? AND kind IN ('service_fee','ai_scan','reopen')`, r.RoundId).
		Scan(&paid); err != nil {
		return err
	}
	vals := make([]money.Cents, 5)
	for i, v := range []string{net, win, bnet, bwin, paid} {
		if vals[i], err = cents(v); err != nil {
			return err
		}
	}
	r.TotalBet = money.Format(vals[0])
	r.KeptNet = money.Format((vals[0] - vals[1]) - (vals[2] - vals[3]))
	r.Paid = money.Format(vals[4])
	return nil
}

// HistoryReport ค่าบริการที่ตัดแล้ว งวดใหม่ไปเก่า
func (s *Service) HistoryReport(ctx context.Context, req *dbv1.HistoryReportRequest) (*dbv1.HistoryReportResponse, error) {
	if err := access.Master(req.GetCaller()); err != nil {
		return nil, err
	}
	q := `SELECT o.id, o.code, o.name, r.id, r.period_date, f.base_kept, f.base_betout_top, f.base_betout_bottom, f.user_count, f.amount, f.charged_at
		FROM round_fee_charges f JOIN rounds r ON r.id = f.round_id JOIN owners o ON o.id = f.owner_id WHERE 1 = 1`
	var args []any
	if v := strings.TrimSpace(req.GetName()); v != "" {
		q += ` AND o.name LIKE ?`
		args = append(args, like(v))
	}
	if v := strings.TrimSpace(req.GetCode()); v != "" {
		q += ` AND o.code LIKE ?`
		args = append(args, like(v))
	}
	for _, d := range []struct{ v, op string }{{req.GetFrom(), ">="}, {req.GetTo(), "<="}} {
		if d.v == "" {
			continue
		}
		if _, err := time.Parse("2006-01-02", d.v); err != nil {
			return nil, status.Error(codes.InvalidArgument, "วันที่ไม่ถูกต้อง")
		}
		q += ` AND r.period_date ` + d.op + ` ?` // op มาจากค่าคงที่ในโค้ด
		args = append(args, d.v)
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY r.period_date DESC, f.charged_at DESC`, args...)
	if err != nil {
		return nil, s.fail("history", err)
	}
	defer rows.Close()
	res := &dbv1.HistoryReportResponse{}
	for rows.Next() {
		r := &dbv1.HistoryReportRow{Owner: &dbv1.OwnerRef{}}
		var period time.Time
		var charged sql.NullTime
		vals := make([]string, 4)
		if err := rows.Scan(&r.Owner.Id, &r.Owner.Code, &r.Owner.Name, &r.RoundId, &period, &vals[0], &vals[1], &vals[2], &r.Users, &vals[3], &charged); err != nil {
			return nil, s.fail("history.scan", err)
		}
		for i, dst := range []*string{&r.BaseKept, &r.BaseTop, &r.BaseBottom, &r.Amount} {
			c, err := cents(vals[i])
			if err != nil {
				return nil, s.fail("history.money", err)
			}
			*dst = money.Format(c)
		}
		r.PeriodDate = period.Format("2006-01-02")
		if charged.Valid {
			r.ChargedAt = charged.Time.In(store.Bangkok).Format(time.RFC3339)
		}
		res.Rows = append(res.Rows, r)
	}
	return res, rows.Err()
}
