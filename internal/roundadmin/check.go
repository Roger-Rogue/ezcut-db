package roundadmin

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	dbv1 "github.com/Roger-Rogue/ezcut-db/gen/ezcut/db/v1"
	"github.com/Roger-Rogue/ezcut-db/internal/access"
	"github.com/Roger-Rogue/ezcut-db/internal/money"
	"github.com/Roger-Rogue/ezcut-db/internal/rounds"
	"github.com/Roger-Rogue/ezcut-db/internal/store"
)

// ค่าบริการต่องวด (ระบบเดิม ApiController::calculateServiceFee + ServiceFeeCredit อ่านล่าสุด 1 ธ.ค. 2569 commit 435db7f)
//
//	ยอดรวมที่รับไว้ = Σ(รับแล้ว − แทงออกที่ส่งแล้ว) ทุกประเภท (round_number_totals)
//	ยอดสู้บน / สู้ล่าง = แทงออกที่ส่งแล้วของประเภท position top (1-5) / bottom (7-8) (3 ล่าง / 3 หน้า / 3 ท้ายไม่คิด)
//	ผู้ใช้งาน = คนที่มีบรรทัดรับแล้วยอด > 0 ∪ คนที่ส่งแทงออก ∪ เจ้าของ + พนักงานที่เปิดใช้งาน
//	ค่าบริการ = round(Σ ยอด × % + ผู้ใช้ × บาท/คน) เป็นบาทเต็ม ปัดครึ่งออกจากศูนย์ (เหมาจ่าย = round(ค่าเหมา))
type fee struct {
	mode                       string
	flat                       money.Cents
	pctKept, pctTop, pctBottom money.Cents // เปอร์เซ็นต์ × 100 (1.50% = 150)
	perUser                    money.Cents
	kept, top, bottom          money.Cents
	users                      int64
}

// total ค่าบริการที่ต้องตัด (สตางค์ ลงตัวบาท) ยอดติดลบ = 0 (ระบบเดิมติดลบแล้วเครดิตเพิ่ม)
func (f *fee) total() money.Cents {
	var micro *big.Int // หน่วย 1/1,000,000 บาท
	if f.mode == "flat" {
		micro = new(big.Int).Mul(big.NewInt(f.flat), big.NewInt(10_000))
	} else {
		micro = new(big.Int)
		for _, p := range [][2]money.Cents{{f.kept, f.pctKept}, {f.top, f.pctTop}, {f.bottom, f.pctBottom}} {
			micro.Add(micro, new(big.Int).Mul(big.NewInt(p[0]), big.NewInt(p[1])))
		}
		micro.Add(micro, new(big.Int).Mul(big.NewInt(f.users*f.perUser), big.NewInt(10_000)))
	}
	if micro.Sign() <= 0 {
		return 0
	}
	// ปัดเป็นบาทเต็ม ครึ่งขึ้น (ค่าบวกเท่านั้น)
	baht := new(big.Int).Add(micro, big.NewInt(500_000))
	baht.Quo(baht, big.NewInt(1_000_000))
	return baht.Int64() * 100
}

func pctText(p money.Cents) string { return money.Format(p) + "%" }

func (f *fee) breakdown(charged bool) *dbv1.FeeBreakdown {
	b := &dbv1.FeeBreakdown{AlreadyCharged: charged}
	if f.mode == "flat" {
		b.Mode = dbv1.FeeMode_FEE_MODE_FLAT
		b.Rows = []*dbv1.FeeRow{{Label: "เหมาจ่าย", Base: "1", Rate: "", Amount: money.Format(f.flat)}}
	} else {
		b.Mode = dbv1.FeeMode_FEE_MODE_PERCENT
		row := func(label string, base, pct money.Cents) *dbv1.FeeRow {
			amt, _ := money.Percent(base, pct)
			return &dbv1.FeeRow{Label: label, Base: money.Format(base), Rate: pctText(pct), Amount: money.Format(amt)}
		}
		b.Rows = []*dbv1.FeeRow{
			row("ยอดรวมที่รับไว้", f.kept, f.pctKept),
			row("ยอดสู้บน", f.top, f.pctTop),
			row("ยอดสู้ล่าง", f.bottom, f.pctBottom),
			{Label: "จำนวนผู้ใช้งาน", Base: fmt.Sprint(f.users), Rate: money.Format(f.perUser) + " บาท/คน", Amount: money.Format(f.users * f.perUser)},
		}
	}
	b.Total = money.Format(f.total())
	if charged {
		b.Total = "0.00"
	}
	return b
}

func parseCents(dst *money.Cents, v string) error {
	c, err := money.Parse(v)
	*dst = c
	return err
}

// loadFee ค่าตั้งของเจ้าของ + ยอดของงวด
func loadFee(ctx context.Context, q rounds.Querier, ownerID, roundID uint64) (*fee, error) {
	f := &fee{mode: "percent"}
	var flat, pk, pt, pb, pu string
	err := q.QueryRowContext(ctx, `SELECT mode, flat_per_round, pct_kept, pct_betout_top, pct_betout_bottom, per_user FROM owner_fee_settings WHERE owner_id = ?`, ownerID).
		Scan(&f.mode, &flat, &pk, &pt, &pb, &pu)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// ไม่มีค่าตั้ง: ระบบเดิมอ่านได้ null = อัตรา 0
	case err != nil:
		return nil, err
	default:
		for _, p := range []struct {
			dst *money.Cents
			v   string
		}{{&f.flat, flat}, {&f.pctKept, pk}, {&f.pctTop, pt}, {&f.pctBottom, pb}, {&f.perUser, pu}} {
			if err := parseCents(p.dst, p.v); err != nil {
				return nil, err
			}
		}
	}
	var kept, top, bottom string
	if err := q.QueryRowContext(ctx, `SELECT COALESCE(SUM(n.accepted_amount - n.sent_amount), 0),
			COALESCE(SUM(IF(b.position = 'top', n.sent_amount, 0)), 0), COALESCE(SUM(IF(b.position = 'bottom', n.sent_amount, 0)), 0)
		FROM round_number_totals n JOIN bet_types b ON b.id = n.bet_type_id AND b.is_active = 1 WHERE n.round_id = ?`, roundID).
		Scan(&kept, &top, &bottom); err != nil {
		return nil, err
	}
	for _, p := range []struct {
		dst *money.Cents
		v   string
	}{{&f.kept, kept}, {&f.top, top}, {&f.bottom, bottom}} {
		if err := parseCents(p.dst, p.v); err != nil {
			return nil, err
		}
	}
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM (
			SELECT DISTINCT user_id AS id FROM ticket_lines WHERE round_id = ? AND status IN ('accepted','edited') AND amount_effective > 0
			UNION SELECT created_by_user_id FROM betouts WHERE round_id = ? AND status = 'sent' AND created_by_user_id IS NOT NULL
			UNION SELECT id FROM users WHERE owner_id = ? AND role IN ('O','A') AND is_active = 1 AND deleted_at IS NULL) x`,
		roundID, roundID, ownerID).Scan(&f.users); err != nil {
		return nil, err
	}
	return f, nil
}

// feeCharged งวดนี้ไม่ต้องตัดค่าบริการแล้ว: ตรวจไปแล้ว (ตรวจซ้ำ) / เคยย้อนตรวจใหม่ / มีรายการตัดแล้ว
func feeCharged(ctx context.Context, q rounds.Querier, roundID uint64, roundStatus string) (bool, error) {
	if roundStatus == "checked" {
		return true, nil
	}
	var n int
	err := q.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM round_fee_charges WHERE round_id = ?) + (SELECT COUNT(*) FROM round_reopens WHERE round_id = ?)`,
		roundID, roundID).Scan(&n)
	return n > 0, err
}

// ------------------------------------------------------------------ เลขที่ถูกรางวัล

// winningNumbers เลขที่ถูกของแต่ละประเภท (ระบบเดิม saveLotteryPrizeDetail / LotteryPrizeNumbers)
// โต๊ดเก็บทุกลำดับหลัก เทียบกับเลขในโพยแบบตรงตัวได้ทั้งแบบเรียงหลักและแบบที่พิมพ์มา
func winningNumbers(first3, last2 string, front3, back3 []string) map[uint8][]string {
	uniq := func(in []string) []string {
		seen := map[string]bool{}
		var out []string
		for _, n := range in {
			if !seen[n] {
				seen[n] = true
				out = append(out, n)
			}
		}
		sort.Strings(out)
		return out
	}
	digits := func(n string) []string {
		var out []string
		for _, c := range n {
			out = append(out, string(c))
		}
		return uniq(out)
	}
	a, b, c := first3[0:1], first3[1:2], first3[2:3]
	return map[uint8][]string{
		1:  {first3},
		2:  uniq([]string{a + b + c, a + c + b, b + a + c, b + c + a, c + a + b, c + b + a}),
		3:  {first3[1:]},
		4:  uniq([]string{a + b, b + a, a + c, c + a, b + c, c + b}),
		5:  digits(first3),
		6:  uniq(append(append([]string{}, front3...), back3...)),
		7:  {last2},
		8:  digits(last2),
		9:  uniq(front3),
		10: uniq(back3),
	}
}

func digitsOnly(s string, n int) bool {
	return len(s) == n && strings.Trim(s, "0123456789") == ""
}

// ------------------------------------------------------------------ GetCheckInfo

func (s *Service) checkRound(ctx context.Context, q rounds.Querier, ownerID uint64) (*rounds.Row, error) {
	r, err := rounds.LoadCurrent(ctx, q, ownerID, s.now())
	if err != nil {
		return nil, err
	}
	if r == nil || r.Status == "cancelled" {
		return nil, rounds.ErrNoRound
	}
	if r.Status == "open" {
		return nil, precond("ต้องปิดรับก่อนตรวจเลข")
	}
	return r, nil
}

// GetCheckInfo ข้อมูลหน้าตรวจหวย
func (s *Service) GetCheckInfo(ctx context.Context, req *dbv1.GetCheckInfoRequest) (*dbv1.GetCheckInfoResponse, error) {
	c := req.GetCaller()
	if err := access.Admin(c, PermGame); err != nil {
		return nil, err
	}
	r, err := s.checkRound(ctx, s.db, c.GetOwnerId())
	if err != nil {
		return nil, s.fail("checkinfo.round", err)
	}
	f, err := loadFee(ctx, s.db, c.GetOwnerId(), r.ID)
	if err != nil {
		return nil, s.fail("checkinfo.fee", err)
	}
	charged, err := feeCharged(ctx, s.db, r.ID, r.Status)
	if err != nil {
		return nil, s.fail("checkinfo.charged", err)
	}
	var credit string
	if err := s.db.QueryRowContext(ctx, `SELECT credit_balance FROM owners WHERE id = ?`, c.GetOwnerId()).Scan(&credit); err != nil {
		return nil, s.fail("checkinfo.credit", err)
	}
	cc, _ := money.Parse(credit)
	res := &dbv1.GetCheckInfoResponse{Round: r.Proto(c.GetRole(), s.now()), Fee: f.breakdown(charged), Credit: money.Format(cc)}
	if res.Prize, err = rounds.LoadPrize(ctx, s.db, r.ID); err != nil {
		return nil, s.fail("checkinfo.prize", err)
	}
	return res, nil
}

// ------------------------------------------------------------------ CheckRound

// CheckRound ตรวจหวย
func (s *Service) CheckRound(ctx context.Context, req *dbv1.CheckRoundRequest) (*dbv1.CheckRoundResponse, error) {
	c := req.GetCaller()
	if err := access.Admin(c, PermGame); err != nil {
		return nil, err
	}
	first3, last2 := strings.TrimSpace(req.GetFirst3()), strings.TrimSpace(req.GetLast2())
	front, back := req.GetFront3(), req.GetBack3()
	ok := digitsOnly(first3, 3) && digitsOnly(last2, 2) && len(front) == 2 && len(back) == 2
	for _, n := range append(append([]string{}, front...), back...) {
		ok = ok && digitsOnly(n, 3)
	}
	if !ok {
		return nil, status.Error(codes.InvalidArgument, "กรอกผลรางวัลไม่ครบหรือจำนวนหลักไม่ถูกต้อง")
	}
	win := winningNumbers(first3, last2, front, back)
	now := s.now()
	res := &dbv1.CheckRoundResponse{FeeCharged: "0.00"}
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		// 1. ล็อกเจ้าของ + งวด (ตรวจซ้อนกัน / เติมเครดิตพร้อมกัน ต้องรอกัน) แล้วเช็กสถานะด้วยค่าล่าสุด
		var (
			roundID   uint64
			st        string
			autoClose bool
			closeAt   time.Time
			credit    string
		)
		err := tx.QueryRowContext(ctx, `SELECT r.id, r.status, r.auto_close, r.close_at, o.credit_balance
			FROM owners o JOIN rounds r ON r.id = o.current_round_id WHERE o.id = ? FOR UPDATE`, c.GetOwnerId()).
			Scan(&roundID, &st, &autoClose, &closeAt, &credit)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && st == "cancelled") {
			return rounds.ErrNoRound
		}
		if err != nil {
			return err
		}
		if st == "open" && !(autoClose && !now.Before(closeAt)) {
			return precond("ต้องปิดรับก่อนตรวจเลข")
		}
		f, err := loadFee(ctx, tx, c.GetOwnerId(), roundID)
		if err != nil {
			return err
		}
		charged, err := feeCharged(ctx, tx, roundID, st)
		if err != nil {
			return err
		}
		amount := f.total()
		creditC, err := money.Parse(credit)
		if err != nil {
			return err
		}
		if !charged && creditC < amount {
			return precond("เครดิตไม่เพียงพอ")
		}

		// 2. ผลรางวัล + เลขที่ถูก
		if _, err := tx.ExecContext(ctx, `INSERT INTO round_results (round_id, first3, last2, front3_1, front3_2, back3_1, back3_2, entered_at, entered_by_user_id)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON DUPLICATE KEY UPDATE first3 = VALUES(first3), last2 = VALUES(last2), front3_1 = VALUES(front3_1), front3_2 = VALUES(front3_2),
				back3_1 = VALUES(back3_1), back3_2 = VALUES(back3_2), revision = revision + 1, entered_at = VALUES(entered_at), entered_by_user_id = VALUES(entered_by_user_id)`,
			roundID, first3, last2, front[0], front[1], back[0], back[1], now, c.GetId()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM round_winning_numbers WHERE round_id = ?`, roundID); err != nil {
			return err
		}
		var args []any
		for bt := uint8(1); bt <= 10; bt++ {
			for _, n := range win[bt] {
				args = append(args, roundID, bt, n)
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO round_winning_numbers (round_id, bet_type_id, number) VALUES `+
			strings.Repeat(",(?,?,?)", len(args)/3)[1:], args...); err != nil {
			return err
		}

		// 3. ธงถูกรางวัลของทุกบรรทัด (ทุกสถานะ เหมือนระบบเดิม ยอดเงินนับเฉพาะโพยรับแล้วอยู่แล้ว) และยอดถูกต่อสมาชิก
		for _, table := range []string{"ticket_lines", "betout_lines"} {
			if _, err := tx.ExecContext(ctx, `UPDATE `+table+` l LEFT JOIN round_winning_numbers w
				ON w.round_id = l.round_id AND w.bet_type_id = l.bet_type_id AND w.number = l.number
				SET l.is_win = (w.number IS NOT NULL) WHERE l.round_id = ?`, roundID); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE round_member_totals SET win_amount = 0, parent_win_amount = 0 WHERE round_id = ?`, roundID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE round_member_totals m JOIN (
				SELECT user_id, bet_type_id, SUM(payout_if_win) AS w, SUM(IFNULL(parent_payout_if_win, 0)) AS pw
				FROM ticket_lines WHERE round_id = ? AND is_win = 1 AND status IN ('accepted','edited') GROUP BY user_id, bet_type_id) x
				ON x.user_id = m.user_id AND x.bet_type_id = m.bet_type_id
			SET m.win_amount = x.w, m.parent_win_amount = x.pw WHERE m.round_id = ?`, roundID, roundID); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM ticket_lines WHERE round_id = ? AND is_win = 1 AND status IN ('accepted','edited') AND amount_effective > 0`,
			roundID).Scan(&res.WinningLines); err != nil {
			return err
		}

		// 4. สถานะ
		if _, err := tx.ExecContext(ctx, `UPDATE rounds SET status = 'checked', checked_at = ?, checked_by_user_id = ?, is_temp_closed = 0,
			closed_at = IFNULL(closed_at, ?) WHERE id = ?`, now, c.GetId(), now, roundID); err != nil {
			return err
		}

		// 5. ค่าบริการ ตัดครั้งเดียวต่องวด (PRIMARY KEY round_id กันซ้ำอีกชั้น)
		detail := map[string]any{"first3": first3, "last2": last2, "front3": front, "back3": back, "fee": money.Format(amount), "charged": !charged}
		if !charged {
			after := money.Format(creditC - amount)
			if _, err := tx.ExecContext(ctx, `INSERT INTO round_fee_charges (round_id, owner_id, mode, base_kept, base_betout_top, base_betout_bottom, user_count,
				rate_kept, rate_betout_top, rate_betout_bottom, rate_per_user, amount, balance_after, charged_at, charged_by_user_id)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				roundID, c.GetOwnerId(), f.mode, money.Format(f.kept), money.Format(f.top), money.Format(f.bottom), f.users,
				money.Format(f.pctKept), money.Format(f.pctTop), money.Format(f.pctBottom), money.Format(f.perUser), money.Format(amount), after, now, c.GetId()); err != nil {
				return err
			}
			if amount > 0 {
				if _, err := tx.ExecContext(ctx, `UPDATE owners SET credit_balance = ? WHERE id = ?`, after, c.GetOwnerId()); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO credit_ledger (id, owner_id, kind, amount, balance_after, round_id, note, created_at, created_by_user_id)
					VALUES (?, ?, 'service_fee', ?, ?, ?, 'ค่าบริการงวด', ?, ?)`,
					s.ids.Next(), c.GetOwnerId(), money.Format(-amount), after, roundID, now, c.GetId()); err != nil {
					return err
				}
			}
			res.FeeCharged = money.Format(amount)
		}
		return s.audit(ctx, tx, c, "round.check", roundID, detail, now)
	})
	if err != nil {
		return nil, s.fail("check", err)
	}
	return res, nil
}

// FeeEstimate ค่าบริการของงวดตามยอดตอนนี้ (สูตรเดียวกับตอนตรวจหวย) ให้รายงานของ master ใช้
type FeeEstimate struct {
	Kept, Top, Bottom money.Cents
	Users             int64
	Total             money.Cents
}

// EstimateFee ฐานและค่าบริการของงวด (ยังไม่ได้ตัด)
func EstimateFee(ctx context.Context, q rounds.Querier, ownerID, roundID uint64) (*FeeEstimate, error) {
	f, err := loadFee(ctx, q, ownerID, roundID)
	if err != nil {
		return nil, err
	}
	return &FeeEstimate{Kept: f.kept, Top: f.top, Bottom: f.bottom, Users: f.users, Total: f.total()}, nil
}
