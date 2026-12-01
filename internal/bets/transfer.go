package bets

// ส่งผ่านเว็บ (แทงออกเข้าเจ้ามือในระบบ รวมข้ามเว็บ): โพยฝั่งรับ และการทำยอดเป็น 0 เมื่ออีกฝั่งยกเลิก/คืน
//
// กติกาตามระบบเดิม (ApiController::calculateTicketTransfer / saveBetoutTicketStatus / transferTicket /
// checkLotteryFullTransfer / checkLotteryPriceFullTransfer / updateBetoutList และ ExecuteService::deleteTicketBetoutMapping
// อ่านล่าสุด 1 ธ.ค. 2569 commit 0dbca0c):
//   - เลขเต็มของปลายทาง = ไม่รับ, เกินเพดานต่อเลข (บัญชีปลายทางเป็นสมาชิก) = ไม่รับทั้งรายการ, เลขอั้น = รับ
//   - สถานะโพยฝั่งรับ: บัญชีปลายทางตั้งรับอัตโนมัติ = รับแล้ว ไม่งั้นรอยืนยัน (ดูค่าของบัญชีอย่างเดียว เหมือนเดิม)
//   - ฝั่งส่งยกเลิก/ส่งใหม่ = ยอดโพยฝั่งรับเป็น 0 (สถานะคงเดิม), ฝั่งรับคืนโพย = ยอดโพยแทงออกฝั่งส่งเป็น 0
//
// ต่างจากเดิม: ทุกอย่างอยู่ใน transaction เดียวกับการส่ง/คืน (เดิมลบโพยปลายทางก่อนแล้วส่งใหม่ไม่สำเร็จ ยอดหายทั้งสองฝั่ง),
// ยอดรวมต่อเลขของทั้งสองฝั่งปรับในตัว, การคืนแก้เฉพาะโพยแทงออกที่ผูกกับโพยนั้นจริง (เดิม OR ไปโดนใบอื่นที่ id ชนกันได้)

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Roger-Rogue/ezcut-db/internal/ids"
	"github.com/Roger-Rogue/ezcut-db/internal/money"
	"github.com/Roger-Rogue/ezcut-db/internal/roles"
	"github.com/Roger-Rogue/ezcut-db/internal/rounds"
)

var (
	// ErrTransferAccount บัญชีที่รับโพยของเว็บปลายทางใช้งานไม่ได้แล้ว
	ErrTransferAccount = status.Error(codes.FailedPrecondition, "บัญชีที่รับโพยของเว็บปลายทางใช้งานไม่ได้แล้ว กรุณาแก้ไขเจ้ามือ")
	// ErrTransferFull ไม่มีรายการที่ปลายทางรับได้
	ErrTransferFull = status.Error(codes.FailedPrecondition, "เว็บปลายทางมียอดแทงที่เต็มแล้ว กรุณาเปลี่ยนเว็บ")
	errTransferRate = status.Error(codes.FailedPrecondition, "ไม่สามารถแทงโพยได้ เนื่องจากยังไม่กำหนดราคาจ่ายจากเว็บปลายทาง")
)

// TransferTarget บัญชีปลายทาง (โพยฝั่งรับบันทึกเป็นของบัญชีนี้) พร้อมราคาและเพดานของเว็บปลายทาง
type TransferTarget struct {
	OwnerID   uint64
	SiteID    uint64
	m         *member
	rates     map[uint8]Rate
	parent    map[uint8]Rate
	parentSet sql.NullInt64
	caps      map[uint8]money.Cents
}

// UserID บัญชีปลายทาง
func (t *TransferTarget) UserID() uint64 { return t.m.ID }

// LoadTransferTarget บัญชีปลายทางต้องยังใช้งานได้ (ไม่ถูกปิด/ลบ ทั้งบัญชีและเว็บ) และตั้งราคาจ่ายแล้ว
func LoadTransferTarget(ctx context.Context, q Querier, ownerID, userID uint64) (*TransferTarget, error) {
	t := &TransferTarget{OwnerID: ownerID, m: &member{}}
	var active, ownerActive bool
	err := q.QueryRowContext(ctx, `SELECT u.id, u.role, u.code, u.name, u.parent_id, u.current_rate_set_id, u.auto_accept, u.is_active, o.is_active, o.site_id
		FROM users u JOIN owners o ON o.id = u.owner_id
		WHERE u.id = ? AND u.owner_id = ? AND u.deleted_at IS NULL AND o.deleted_at IS NULL`, userID, ownerID).
		Scan(&t.m.ID, &t.m.Role, &t.m.Code, &t.m.Name, &t.m.ParentID, &t.m.RateSetID, &t.m.AutoAccept, &active, &ownerActive, &t.SiteID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrTransferAccount
	}
	if err != nil {
		return nil, err
	}
	if !active || !ownerActive {
		return nil, ErrTransferAccount
	}
	if t.rates, err = loadRates(ctx, q, t.m.RateSetID); err != nil {
		return nil, err
	}
	if len(t.rates) == 0 {
		return nil, errTransferRate
	}
	if t.parentSet, err = parentRateSet(ctx, q, t.m); err != nil {
		return nil, err
	}
	if t.parent, err = loadRates(ctx, q, t.parentSet); err != nil {
		return nil, err
	}
	if t.caps, err = loadCaps(ctx, q, ownerID); err != nil {
		return nil, err
	}
	return t, nil
}

// TransferRoundError งวดปลายทางรับโพยที่ส่งผ่านเว็บได้ไหม (nil = ได้) period = งวดวันที่ของฝั่งส่ง
// ระบบเดิม: ต้องเปิดรับ (ตอนคำนวณดูรับพนักงานด้วย) ก่อนเวลาปิดรับ (เช็กเสมอ ไม่ขึ้นกับปิดอัตโนมัติ) และงวดวันที่เดียวกัน
// ระบบใหม่เพิ่ม: ปลายทางปิดชั่วคราวอยู่ = ไม่รับ (สมาชิกของปลายทางเองก็แทงไม่ได้)
func TransferRoundError(r *rounds.Row, period, now time.Time) error {
	switch {
	case r == nil || r.Status == "cancelled":
		return status.Error(codes.FailedPrecondition, "ไม่สามารถส่งโพยได้ เนื่องจากระบบปลายทางยังไม่ได้เปิดรับ")
	case r.Status != "open" || !r.StaffCanBet || r.TempClosed:
		return status.Error(codes.FailedPrecondition, "ไม่สามารถส่งโพยได้ เนื่องจากระบบปลายทางปิดรับแล้ว")
	case !now.Before(r.CloseAt):
		return status.Error(codes.FailedPrecondition, "ไม่สามารถส่งโพยได้ เนื่องจากเลยเวลาปิดรับของระบบปลายทางแล้ว")
	case r.PeriodDate.Format("2006-01-02") != period.Format("2006-01-02"):
		return status.Error(codes.FailedPrecondition, "ไม่สามารถส่งโพยได้ เนื่องจากงวดของระบบปลายทางไม่ตรงกับงวดนี้")
	}
	return nil
}

// LockTransferRound งวดปัจจุบันของเว็บปลายทาง ล็อกแบบแชร์ (ลำดับเดียวกับบันทึกโพยของปลายทาง)
func LockTransferRound(ctx context.Context, tx *sql.Tx, ownerID uint64) (*rounds.Row, error) {
	var r rounds.Row
	err := tx.QueryRowContext(ctx, `
		SELECT r.id, r.owner_id, r.period_date, r.close_at, r.auto_close, r.status, r.staff_can_bet, r.is_temp_closed, r.ai_scan_enabled
		FROM owners o JOIN rounds r ON r.id = o.current_round_id WHERE o.id = ? FOR SHARE`, ownerID).
		Scan(&r.ID, &r.OwnerID, &r.PeriodDate, &r.CloseAt, &r.AutoClose, &r.Status, &r.StaffCanBet, &r.TempClosed, &r.AIScan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &r, err
}

// EvaluateTransfer ตัดสินรายการที่จะส่งเข้าปลายทาง
// forUpdate = ใน transaction ที่ล็อกงวดปลายทางแล้ว (ล็อกแถวยอดรวมตามลำดับคีย์)
// exclude = โพยฝั่งรับเดิมของใบนี้ (คำนวณก่อนส่งใหม่เข้าเว็บเดิม ยอดเดิมจะถูกทำเป็น 0 ตอนส่ง จึงไม่นับ) 0 = ไม่มี
func EvaluateTransfer(ctx context.Context, q Querier, t *TransferTarget, roundID uint64, lines []Line, forUpdate bool, exclude uint64) ([]Eval, error) {
	lim, _, _, err := loadLimits(ctx, q, roundID)
	if err != nil {
		return nil, err
	}
	keys := sortedKeys(lines)
	used, err := loadUsed(ctx, q, roundID, keys, forUpdate)
	if err != nil {
		return nil, err
	}
	if forUpdate && len(used) != len(keys) {
		if err := insertTotals(ctx, q, roundID, keys); err != nil {
			return nil, err
		}
		if used, err = loadUsed(ctx, q, roundID, keys, true); err != nil {
			return nil, err
		}
	}
	if exclude != 0 {
		rows, err := q.QueryContext(ctx, `SELECT bet_type_id, number, amount_effective FROM ticket_lines WHERE ticket_id = ? AND round_id = ?`, exclude, roundID)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var k Key
			var eff string
			if err := rows.Scan(&k.BetType, &k.Number, &eff); err != nil {
				rows.Close()
				return nil, err
			}
			c, err := money.Parse(eff)
			if err != nil {
				rows.Close()
				return nil, err
			}
			if _, ok := used[k]; ok {
				used[k] -= c
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	// เลขเต็มไม่รับเสมอ (BetClosed = false) เพดานบังคับเฉพาะบัญชีสมาชิก (ระบบเดิม role_id != 1)
	return Evaluate(lines, lim, State{Used: used, Caps: t.caps, CheckCaps: roles.IsMember(t.m.Role)}), nil
}

// SaveTransfer บันทึกโพยฝั่งรับจากรายการที่รับได้ ใน transaction ที่เรียก EvaluateTransfer(forUpdate) แล้ว คืน id โพย
func SaveTransfer(ctx context.Context, tx *sql.Tx, gen *ids.Generator, t *TransferTarget, roundID uint64, evals []Eval, transferID uint64, now time.Time) (uint64, error) {
	var keep []saved
	var accepted []Line
	for _, e := range evals {
		if !e.Flag.Rejected() {
			keep = append(keep, saved{Eval: e})
			accepted = append(accepted, e.Line)
		}
	}
	if len(keep) == 0 {
		return 0, ErrTransferFull
	}
	st := "pending"
	if t.m.AutoAccept {
		st = "accepted"
	}
	return writeTicket(ctx, tx, gen, &ticketWrite{
		roundID: roundID, ownerID: t.OwnerID, m: t.m, source: "transfer", status: st,
		rates: t.rates, parent: t.parent, parentSet: t.parentSet, keep: keep, keys: sortedKeys(accepted), transferID: transferID, now: now,
	})
}

// RevertTransferTicket ฝั่งส่งยกเลิก/ส่งใหม่: ยอดทุกรายการของโพยฝั่งรับเป็น 0 (สถานะโพยคงเดิม เหมือนระบบเดิม)
// และปรับยอดรวมของงวดปลายทาง ผู้เรียกล็อกงวดปลายทางแบบแชร์แล้ว
func RevertTransferTicket(ctx context.Context, tx *sql.Tx, ticketID uint64, now time.Time) error {
	rows, err := tx.QueryContext(ctx, `SELECT round_id, user_id, bet_type_id, number, amount_effective, discount_amount, parent_discount_amount, is_reduced
		FROM ticket_lines WHERE ticket_id = ? ORDER BY id FOR UPDATE`, ticketID)
	if err != nil {
		return err
	}
	type line struct {
		queueLine
		roundID uint64
	}
	var lines []line
	for rows.Next() {
		var l line
		var eff, disc string
		var pdisc sql.NullString
		if err := rows.Scan(&l.roundID, &l.userID, &l.key.BetType, &l.key.Number, &eff, &disc, &pdisc, &l.reduced); err != nil {
			rows.Close()
			return err
		}
		var perr error
		if l.eff, perr = money.Parse(eff); perr == nil {
			if l.disc, perr = money.Parse(disc); perr == nil {
				l.pdisc, perr = money.Parse(nullZero(pdisc))
			}
		}
		if perr != nil {
			rows.Close()
			return perr
		}
		if l.eff > 0 {
			lines = append(lines, l)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var st string
	err = tx.QueryRowContext(ctx, `SELECT status FROM tickets WHERE id = ? FOR UPDATE`, ticketID).Scan(&st)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (st == "returned" || len(lines) == 0)) {
		return nil
	}
	if err != nil {
		return err
	}
	roundID := lines[0].roundID

	type agg struct{ acc, pend, red money.Cents }
	byKey := map[Key]*agg{}
	type mKey struct {
		user uint64
		bt   uint8
	}
	byMember := map[mKey]*queueLine{}
	var keyList []Line
	for _, l := range lines {
		a := byKey[l.key]
		if a == nil {
			a = &agg{}
			byKey[l.key] = a
			keyList = append(keyList, Line{Key: l.key})
		}
		if st == "pending" {
			a.pend += l.eff
			continue
		}
		a.acc += l.eff
		if l.reduced {
			a.red += l.eff
		}
		mk := mKey{l.userID, l.key.BetType}
		m := byMember[mk]
		if m == nil {
			m = &queueLine{}
			byMember[mk] = m
		}
		m.eff += l.eff
		m.disc += l.disc
		m.pdisc += l.pdisc
	}
	keys := sortedKeys(keyList)
	if err := LockTotals(ctx, tx, roundID, keys); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE ticket_lines SET amount_effective = 0, discount_amount = 0, payout_if_win = 0,
		parent_discount_amount = IF(parent_discount_amount IS NULL, NULL, 0), parent_payout_if_win = IF(parent_payout_if_win IS NULL, NULL, 0),
		is_changed = 1 WHERE ticket_id = ? AND amount_effective > 0`, ticketID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE tickets SET total_effective = 0, updated_at = ? WHERE id = ?`, now, ticketID); err != nil {
		return err
	}
	for _, k := range keys {
		a := byKey[k]
		if _, err := tx.ExecContext(ctx, `UPDATE round_number_totals
			SET accepted_amount = accepted_amount - ?, pending_amount = pending_amount - ?, reduced_amount = reduced_amount - ?
			WHERE round_id = ? AND bet_type_id = ? AND number = ?`,
			money.Format(a.acc), money.Format(a.pend), money.Format(a.red), roundID, k.BetType, k.Number); err != nil {
			return err
		}
	}
	for mk, m := range byMember {
		if _, err := tx.ExecContext(ctx, `UPDATE round_member_totals SET amount = amount - ?, discount_amount = discount_amount - ?,
			parent_discount_amount = parent_discount_amount - ? WHERE round_id = ? AND user_id = ? AND bet_type_id = ?`,
			money.Format(m.eff), money.Format(m.disc), money.Format(m.pdisc), roundID, mk.user, mk.bt); err != nil {
			return err
		}
	}
	return nil
}

// rejectTransfers ฝั่งรับคืนโพยที่รับมาจากการส่งผ่านเว็บ: โพยแทงออกฝั่งส่งยอดเป็น 0 คืนยอดรับไว้ของฝั่งส่ง
// และ transfers เป็น rejected (เรียกใน transaction ของ Decide หลังล็อกฝั่งรับแล้ว)
func rejectTransfers(ctx context.Context, tx *sql.Tx, ticketIDs []uint64, now time.Time) error {
	marks, args := inArgs(ticketIDs)
	rows, err := tx.QueryContext(ctx, `SELECT id, betout_id FROM transfers WHERE target_ticket_id IN (`+marks+`) AND status = 'accepted' ORDER BY id FOR UPDATE`, args...)
	if err != nil {
		return err
	}
	type tr struct{ id, betout uint64 }
	var list []tr
	for rows.Next() {
		var t tr
		if err := rows.Scan(&t.id, &t.betout); err != nil {
			rows.Close()
			return err
		}
		list = append(list, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, t := range list {
		if err := ZeroBetout(ctx, tx, t.betout); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE transfers SET status = 'rejected', reverted_at = ? WHERE id = ?`, now, t.id); err != nil {
			return err
		}
	}
	return nil
}

// ZeroBetout ยอดทุกรายการของโพยแทงออกเป็น 0 (ยอดเดิมเก็บใน original_amount) ถ้าใบนั้นส่งแล้วหักยอดส่งออกของงวดฝั่งส่ง
// ล็อกตามลำดับเดียวกับงานแทงออก: งวด (แชร์) → ใบ → บรรทัด → ยอดรวม (สถานะใบคงเดิม เหมือนระบบเดิม)
func ZeroBetout(ctx context.Context, tx *sql.Tx, betoutID uint64) error {
	var roundID uint64
	if err := tx.QueryRowContext(ctx, `SELECT round_id FROM betouts WHERE id = ?`, betoutID).Scan(&roundID); err != nil {
		return err
	}
	var rid uint64
	if err := tx.QueryRowContext(ctx, `SELECT id FROM rounds WHERE id = ? FOR SHARE`, roundID).Scan(&rid); err != nil {
		return err
	}
	var st string
	if err := tx.QueryRowContext(ctx, `SELECT status FROM betouts WHERE id = ? FOR UPDATE`, betoutID).Scan(&st); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT bet_type_id, number, amount FROM betout_lines WHERE betout_id = ? ORDER BY id FOR UPDATE`, betoutID)
	if err != nil {
		return err
	}
	by := map[Key]money.Cents{}
	var keyList []Line
	for rows.Next() {
		var k Key
		var amt string
		if err := rows.Scan(&k.BetType, &k.Number, &amt); err != nil {
			rows.Close()
			return err
		}
		c, err := money.Parse(amt)
		if err != nil {
			rows.Close()
			return err
		}
		if c <= 0 {
			continue
		}
		if _, ok := by[k]; !ok {
			keyList = append(keyList, Line{Key: k})
		}
		by[k] += c
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(by) == 0 {
		return nil
	}
	if st == "sent" {
		keys := sortedKeys(keyList)
		if err := LockTotals(ctx, tx, roundID, keys); err != nil {
			return err
		}
		for _, k := range keys {
			if _, err := tx.ExecContext(ctx, `UPDATE round_number_totals SET sent_amount = sent_amount - ? WHERE round_id = ? AND bet_type_id = ? AND number = ?`,
				money.Format(by[k]), roundID, k.BetType, k.Number); err != nil {
				return err
			}
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE betout_lines SET original_amount = amount, amount = 0,
		discount_amount = IF(discount_amount IS NULL, NULL, 0), payout_if_win = IF(payout_if_win IS NULL, NULL, 0), is_changed = 1
		WHERE betout_id = ? AND amount > 0`, betoutID)
	return err
}
