package betout

// ส่งผ่านเว็บ (เจ้ามือในระบบ รวมข้ามเว็บ): คำนวณก่อนส่ง, สร้าง transfers + โพยฝั่งรับ, ทำโพยฝั่งรับเป็น 0 ตอนยกเลิก/ส่งใหม่
// กติกาอยู่ที่ bets/transfer.go และ proto/ezcut/db/v1/betout.proto (SendBetout)

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	dbv1 "github.com/Roger-Rogue/ezcut-db/gen/ezcut/db/v1"
	"github.com/Roger-Rogue/ezcut-db/internal/access"
	"github.com/Roger-Rogue/ezcut-db/internal/bets"
	"github.com/Roger-Rogue/ezcut-db/internal/money"
	"github.com/Roger-Rogue/ezcut-db/internal/rounds"
)

var (
	errExternal       = status.Error(codes.FailedPrecondition, "เจ้ามือนี้เป็นเว็บนอกระบบ ส่งผ่านเว็บไม่ได้ กรุณาพิมพ์ส่งหรือบันทึกไฟล์")
	errNoTarget       = status.Error(codes.FailedPrecondition, "ยังไม่ได้ผูกบัญชีของเว็บปลายทาง กรุณาแก้ไขเจ้ามือ")
	errTransferLocked = status.Error(codes.FailedPrecondition, "ไม่สามารถส่งใหม่หรือยกเลิกได้ เนื่องจากเลยเวลาปิดรับของระบบปลายทางแล้ว")
	errExpected       = status.Error(codes.FailedPrecondition, "ยอดที่เว็บปลายทางรับได้เปลี่ยนไป กรุณากดคำนวณใหม่")
	errWholeBaht      = status.Error(codes.FailedPrecondition, "ส่งผ่านเว็บได้เฉพาะยอดเต็มบาท")
	errNoLines        = status.Error(codes.FailedPrecondition, "ไม่สามารถส่งโพยได้เนื่องจากยอดแทงคือ 0 บาท")
)

type dealerInfo struct {
	kind                             string
	rateSet, targetOwner, targetUser sql.NullInt64
}

func (s *Service) loadDealer(ctx context.Context, ownerID, id uint64) (*dealerInfo, error) {
	d := &dealerInfo{}
	err := s.db.QueryRowContext(ctx, `SELECT kind, current_rate_set_id, target_owner_id, target_user_id FROM dealers
		WHERE id = ? AND owner_id = ? AND deleted_at IS NULL`, id, ownerID).Scan(&d.kind, &d.rateSet, &d.targetOwner, &d.targetUser)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errDealer
	}
	return d, err
}

// dealerRates ราคาจ่ายเจ้ามือ [ราคาจ่าย, ส่วนลด%] ต่อประเภท
func (s *Service) dealerRates(ctx context.Context, rateSet sql.NullInt64) (map[uint8][2]money.Cents, error) {
	rates := map[uint8][2]money.Cents{}
	if !rateSet.Valid {
		return rates, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT bet_type_id, pay_rate, discount_pct FROM rate_set_items WHERE rate_set_id = ?`, rateSet.Int64)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var bt uint8
		var pay, disc string
		if err := rows.Scan(&bt, &pay, &disc); err != nil {
			return nil, err
		}
		p, err1 := money.Parse(pay)
		d, err2 := money.Parse(disc)
		if err1 != nil || err2 != nil {
			return nil, errors.Join(err1, err2)
		}
		rates[bt] = [2]money.Cents{p, d}
	}
	return rates, rows.Err()
}

// webPlan ปลายทางของการส่งผ่านเว็บ (อ่านก่อนเปิด transaction แล้วตรวจซ้ำในนั้น)
type webPlan struct {
	target     *bets.TransferTarget
	round      *rounds.Row
	sourceSite uint64
}

// planWeb ตรวจเจ้ามือ บัญชีปลายทาง และงวดปลายทาง (r = งวดฝั่งส่ง)
func (s *Service) planWeb(ctx context.Context, ownerID uint64, r *rounds.Row, d *dealerInfo, now time.Time) (*webPlan, error) {
	if d.kind != "in_system" || !d.targetOwner.Valid {
		return nil, errExternal
	}
	if !d.targetUser.Valid {
		return nil, errNoTarget
	}
	t, err := bets.LoadTransferTarget(ctx, s.db, uint64(d.targetOwner.Int64), uint64(d.targetUser.Int64))
	if err != nil {
		return nil, err
	}
	tr, err := rounds.LoadCurrent(ctx, s.db, t.OwnerID, now)
	if err != nil {
		return nil, err
	}
	if err := bets.TransferRoundError(tr, r.PeriodDate, now); err != nil {
		return nil, err
	}
	p := &webPlan{target: t, round: tr}
	if err := s.db.QueryRowContext(ctx, `SELECT site_id FROM owners WHERE id = ?`, ownerID).Scan(&p.sourceSite); err != nil {
		return nil, err
	}
	return p, nil
}

// transferLines รายการที่ส่ง (ยอด > 0) idx = ตำแหน่งใน lines
func transferLines(lines []lineVal) ([]bets.Line, []int, error) {
	var in []bets.Line
	var idx []int
	for i, l := range lines {
		if l.amount <= 0 {
			continue
		}
		if l.amount%100 != 0 {
			return nil, nil, errWholeBaht
		}
		in = append(in, bets.Line{Row: uint32(len(in)), Key: l.key, Amount: int64(l.amount / 100)})
		idx = append(idx, i)
	}
	if len(in) == 0 {
		return nil, nil, errNoLines
	}
	return in, idx, nil
}

// transferTx ส่งเข้าปลายทางใน transaction ของการส่ง (ล็อกฝั่งส่งแล้ว) คืนยอดใหม่ของแต่ละบรรทัด (ไม่รับ = 0)
// และ payout_pct ของบรรทัดที่เป็นเลขอั้นแบบ % ของปลายทาง
func (s *Service) transferTx(ctx context.Context, tx *sql.Tx, c *dbv1.Caller, r *rounds.Row, p *webPlan, betoutID uint64,
	lines []lineVal, expected money.Cents, now time.Time) (map[uint64]money.Cents, map[uint64]money.Cents, error) {
	tr, err := bets.LockTransferRound(ctx, tx, p.target.OwnerID)
	if err != nil {
		return nil, nil, err
	}
	if tr != nil && tr.ID != p.round.ID {
		return nil, nil, status.Error(codes.FailedPrecondition, "งวดของระบบปลายทางเปลี่ยนแล้ว กรุณาคำนวณใหม่")
	}
	if err := bets.TransferRoundError(tr, r.PeriodDate, now); err != nil {
		return nil, nil, err
	}
	in, idx, err := transferLines(lines)
	if err != nil {
		return nil, nil, err
	}
	evals, err := bets.EvaluateTransfer(ctx, tx, p.target, tr.ID, in, true, 0)
	if err != nil {
		return nil, nil, err
	}
	amounts, pcts := map[uint64]money.Cents{}, map[uint64]money.Cents{}
	var accepted money.Cents
	for j, e := range evals {
		l := lines[idx[j]]
		if e.Flag.Rejected() {
			amounts[l.id] = 0
			continue
		}
		amounts[l.id] = l.amount
		accepted += l.amount
		if e.Reduced != nil && !e.Reduced.Fixed {
			pcts[l.id] = e.Reduced.Pct
		}
	}
	if expected >= 0 && accepted != expected {
		return nil, nil, errExpected
	}
	if accepted == 0 {
		return nil, nil, bets.ErrTransferFull
	}
	transferID := s.ids.Next()
	uid := make([]byte, 16)
	if _, err := rand.Read(uid); err != nil {
		return nil, nil, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO transfers (id, transfer_uid, betout_id, source_site_id, source_owner_id, target_site_id, target_owner_id,
		target_round_id, target_user_id, status, target_close_at, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'accepted', ?, ?)`,
		transferID, uid, betoutID, p.sourceSite, c.GetOwnerId(), p.target.SiteID, p.target.OwnerID, tr.ID, p.target.UserID(), tr.CloseAt, now); err != nil {
		return nil, nil, err
	}
	ticketID, err := bets.SaveTransfer(ctx, tx, s.ids, p.target, tr.ID, evals, transferID, now)
	if err != nil {
		return nil, nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE transfers SET target_ticket_id = ? WHERE id = ?`, ticketID, transferID); err != nil {
		return nil, nil, err
	}
	return amounts, pcts, nil
}

// revertTransfer ใบที่ส่งผ่านเว็บอยู่ (ยกเลิก / ส่งใหม่): โพยฝั่งรับยอดเป็น 0 และ transfers เป็น reverted
// ทำได้ก่อนเวลาปิดรับของปลายทาง และงวดปลายทางยังไม่ออกผล (ระบบเดิมซ่อนปุ่มส่งใหม่หลังเวลาปิดรับของปลายทาง)
// ไม่มีการโอนที่ค้างอยู่ (ปลายทางคืนโพยแล้ว / ข้อมูลที่ย้ายมาไม่มี) = ไม่ต้องทำอะไร
func (s *Service) revertTransfer(ctx context.Context, tx *sql.Tx, betoutID uint64, now time.Time) error {
	rows, err := tx.QueryContext(ctx, `SELECT id, target_round_id, target_ticket_id, target_close_at FROM transfers
		WHERE betout_id = ? AND status = 'accepted' ORDER BY id FOR UPDATE`, betoutID)
	if err != nil {
		return err
	}
	type tr struct {
		id            uint64
		round, ticket sql.NullInt64
		closeAt       sql.NullTime
	}
	var list []tr
	for rows.Next() {
		var t tr
		if err := rows.Scan(&t.id, &t.round, &t.ticket, &t.closeAt); err != nil {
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
		if t.closeAt.Valid && !now.Before(t.closeAt.Time) {
			return errTransferLocked
		}
		if t.round.Valid && t.ticket.Valid {
			var st string
			err := tx.QueryRowContext(ctx, `SELECT status FROM rounds WHERE id = ? FOR SHARE`, t.round.Int64).Scan(&st)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			switch {
			case st == "checked":
				return errTransferLocked
			case st != "" && st != "cancelled":
				if err := bets.RevertTransferTicket(ctx, tx, uint64(t.ticket.Int64), now); err != nil {
					return err
				}
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE transfers SET status = 'reverted', reverted_at = ? WHERE id = ?`, now, t.id); err != nil {
			return err
		}
	}
	return nil
}

// transferState สถานะการส่งผ่านเว็บล่าสุดของใบ: locked = ส่งใหม่/ยกเลิกไม่ได้แล้ว, note = ข้อความให้ผู้ใช้
func (s *Service) transferState(ctx context.Context, betoutID uint64, now time.Time) (bool, string, error) {
	var st string
	var closeAt sql.NullTime
	err := s.db.QueryRowContext(ctx, `SELECT status, target_close_at FROM transfers WHERE betout_id = ? ORDER BY id DESC LIMIT 1`, betoutID).Scan(&st, &closeAt)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, "", nil
	case err != nil:
		return false, "", err
	case st == "rejected":
		return false, "เว็บปลายทางคืนโพยแล้ว", nil
	case st == "accepted" && closeAt.Valid && !now.Before(closeAt.Time):
		return true, "เลยเวลาปิดรับของเว็บปลายทางแล้ว ส่งใหม่หรือยกเลิกไม่ได้", nil
	}
	return false, "", nil
}

// PreviewWebSend คำนวณก่อนส่งผ่านเว็บ (ระบบเดิม calculateTicketTransfer) ไม่บันทึกอะไร
func (s *Service) PreviewWebSend(ctx context.Context, req *dbv1.PreviewWebSendRequest) (*dbv1.PreviewWebSendResponse, error) {
	c := req.GetCaller()
	if err := access.Admin(c, PermView); err != nil {
		return nil, err
	}
	r, err := s.requireSave(ctx, c)
	if err != nil {
		return nil, s.fail("preview.form", err)
	}
	var st string
	err = s.db.QueryRowContext(ctx, `SELECT status FROM betouts WHERE id = ? AND owner_id = ? AND round_id = ?`, req.GetId(), c.GetOwnerId(), r.ID).Scan(&st)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNotFound
	}
	if err != nil {
		return nil, s.fail("preview.betout", err)
	}
	if st == "cancelled" {
		return nil, status.Error(codes.FailedPrecondition, "โพยใบนี้ยกเลิกไปแล้ว")
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, bet_type_id, number, amount FROM betout_lines WHERE betout_id = ? ORDER BY id`, req.GetId())
	if err != nil {
		return nil, s.fail("preview.lines", err)
	}
	var lines []lineVal
	for rows.Next() {
		var l lineVal
		var amt string
		if err := rows.Scan(&l.id, &l.key.BetType, &l.key.Number, &amt); err != nil {
			rows.Close()
			return nil, s.fail("preview.lines", err)
		}
		if l.amount, err = money.Parse(amt); err != nil {
			rows.Close()
			return nil, s.fail("preview.lines", err)
		}
		lines = append(lines, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, s.fail("preview.lines", err)
	}
	in, idx, err := transferLines(lines)
	if err != nil {
		return nil, err
	}
	d, err := s.loadDealer(ctx, c.GetOwnerId(), req.GetDealerId())
	if err != nil {
		return nil, s.fail("preview.dealer", err)
	}
	now := s.now()
	p, err := s.planWeb(ctx, c.GetOwnerId(), r, d, now)
	if err != nil {
		return nil, s.fail("preview.target", err)
	}
	// ส่งใหม่เข้างวดเดิมของปลายทาง: ยอดของโพยฝั่งรับเดิมจะถูกทำเป็น 0 ตอนส่ง จึงไม่นับเป็นยอดที่ใช้ไปแล้ว
	var exclude uint64
	var oldTicket sql.NullInt64
	err = s.db.QueryRowContext(ctx, `SELECT target_ticket_id FROM transfers WHERE betout_id = ? AND status = 'accepted' AND target_round_id = ?
		ORDER BY id DESC LIMIT 1`, req.GetId(), p.round.ID).Scan(&oldTicket)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, s.fail("preview.old", err)
	}
	if oldTicket.Valid {
		exclude = uint64(oldTicket.Int64)
	}
	evals, err := bets.EvaluateTransfer(ctx, s.db, p.target, p.round.ID, in, false, exclude)
	if err != nil {
		return nil, s.fail("preview.eval", err)
	}
	res := &dbv1.PreviewWebSendResponse{}
	var total, accepted money.Cents
	for j, e := range evals {
		l := lines[idx[j]]
		acc := l.amount
		if e.Flag.Rejected() {
			acc = 0
		}
		total += l.amount
		accepted += acc
		res.Lines = append(res.Lines, &dbv1.WebSendLine{BetType: uint32(l.key.BetType), Number: l.key.Number, Amount: money.Format(l.amount),
			Accepted: money.Format(acc), Flag: dbv1.LineFlag(e.Flag), Note: e.Note})
	}
	res.Total, res.Accepted = money.Format(total), money.Format(accepted)
	return res, nil
}
