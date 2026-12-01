package bets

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
	"github.com/Roger-Rogue/ezcut-db/internal/money"
	"github.com/Roger-Rogue/ezcut-db/internal/rounds"
	"github.com/Roger-Rogue/ezcut-db/internal/store"
)

// MaxQueueBatch รับ/คืนโพยได้ครั้งละไม่เกินนี้
const MaxQueueBatch = 500

// Queue คิวโพยรอยืนยัน (ezcut.db.v1.QueueService) ระบบเดิม getLotterySummaryQueue / updateTickeQueue
//
// ต่างจากระบบเดิม: ตัดสินเฉพาะโพยรอยืนยันของงวดปัจจุบันในเว็บของผู้เรียก (เดิมเปลี่ยนสถานะตาม id ที่ส่งมาตรง ๆ)
// และงวดที่ตรวจผลแล้วรับ/คืนโพยไม่ได้ (เดิมไม่เช็ก ทำให้ยอดถูกรางวัลไม่ตรงจนกว่าจะตรวจซ้ำ)
type Queue struct {
	dbv1.UnimplementedQueueServiceServer
	db  *sql.DB
	log *slog.Logger
	now func() time.Time
}

// NewQueue สร้างบริการ
func NewQueue(db *sql.DB, log *slog.Logger) *Queue {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Queue{db: db, log: log, now: func() time.Time { return time.Now().In(store.Bangkok) }}
}

func (q *Queue) fail(op string, err error) error {
	if _, ok := status.FromError(err); ok {
		return err
	}
	q.log.Error("queue", "op", op, "error", err.Error())
	return errInternal
}

// ListQueue โพยรอยืนยันของสมาชิกในงวดปัจจุบัน
func (q *Queue) ListQueue(ctx context.Context, req *dbv1.ListQueueRequest) (*dbv1.ListQueueResponse, error) {
	c := req.GetCaller()
	if err := access.Admin(c, access.PermSummary); err != nil {
		return nil, err
	}
	r, err := rounds.LoadActive(ctx, q.db, c.GetOwnerId(), q.now())
	if err != nil {
		return nil, q.fail("list.round", err)
	}
	// ใบที่ = ลำดับในโพยทั้งหมดของสมาชิกในงวด (นับทุกสถานะ เหมือน ticket_num ของ v_ticket_sum_price_detail)
	rows, err := q.db.QueryContext(ctx, `SELECT id, no, created_at, total_effective FROM (
			SELECT id, status, created_at, total_effective, ROW_NUMBER() OVER (ORDER BY id) AS no
			FROM tickets WHERE round_id = ? AND user_id = ? AND owner_id = ?) x
		WHERE status = 'pending' ORDER BY id`, r.ID, req.GetMemberId(), c.GetOwnerId())
	if err != nil {
		return nil, q.fail("list", err)
	}
	defer rows.Close()
	res := &dbv1.ListQueueResponse{}
	for rows.Next() {
		t := &dbv1.QueueTicket{}
		var created time.Time
		var amt string
		if err := rows.Scan(&t.Id, &t.TicketNo, &created, &amt); err != nil {
			return nil, q.fail("list.scan", err)
		}
		cents, err := money.Parse(amt)
		if err != nil {
			return nil, q.fail("list.amount", err)
		}
		t.SentAt, t.Amount = created.In(store.Bangkok).Format(time.RFC3339), money.Format(cents)
		res.Tickets = append(res.Tickets, t)
	}
	if err := rows.Err(); err != nil {
		return nil, q.fail("list.rows", err)
	}
	return res, nil
}

type queueLine struct {
	ticketID, userID uint64
	key              Key
	eff, disc, pdisc money.Cents
	reduced          bool
}

// DecideQueue รับ / คืนโพยรอยืนยัน
func (q *Queue) DecideQueue(ctx context.Context, req *dbv1.DecideQueueRequest) (*dbv1.DecideQueueResponse, error) {
	c := req.GetCaller()
	if err := access.Admin(c, access.PermSummary); err != nil {
		return nil, err
	}
	accept := req.GetDecision() == dbv1.QueueDecision_QUEUE_DECISION_ACCEPT
	if !accept && req.GetDecision() != dbv1.QueueDecision_QUEUE_DECISION_RETURN {
		return nil, status.Error(codes.InvalidArgument, "ไม่ระบุว่าจะรับหรือคืนโพย")
	}
	ids := uniqueIDs(req.GetTicketIds())
	if len(ids) == 0 {
		return nil, status.Error(codes.InvalidArgument, "กรุณาเลือกโพย")
	}
	if len(ids) > MaxQueueBatch {
		return nil, status.Error(codes.InvalidArgument, "เลือกโพยได้ครั้งละไม่เกิน 500 ใบ")
	}
	now := q.now()
	var res *dbv1.DecideQueueResponse
	err := store.InTxRetry(ctx, q.db, 3, func(tx *sql.Tx) error {
		var err error
		var n, skipped int
		n, skipped, err = Decide(ctx, tx, c, ids, accept, false, now)
		res = &dbv1.DecideQueueResponse{Decided: uint32(n), Skipped: uint32(skipped)}
		return err
	})
	if err != nil {
		return nil, q.fail("decide", err)
	}
	return res, nil
}

// Decide รับ (รอยืนยัน → รับแล้ว) หรือคืนโพยทั้งใบ ใน transaction ของผู้เรียก ปรับยอดรวมต่อเลขและต่อสมาชิกในตัว
// returnAccepted = คืนโพยที่รับแล้ว/แก้ไขแล้วได้ด้วย (หน้าดูโพย) คิวโพยคืนได้เฉพาะรอยืนยัน
// ทำเฉพาะใบของงวดปัจจุบันในเว็บของผู้เรียกที่สถานะเข้าเงื่อนไข ใบอื่นนับเป็น skipped ไม่ error
// งวดตรวจผลแล้ว/ยกเลิก = error (ระบบเดิมไม่เช็ก) ผู้เรียกต้องตรวจสิทธิ์ก่อน
// คืนโพยที่รับมาจากการส่งผ่านเว็บ = โพยแทงออกฝั่งส่งยอดเป็น 0 ใน transaction เดียวกัน (ระบบเดิม deleteTicketBetoutMapping 'tb')
func Decide(ctx context.Context, tx *sql.Tx, c *dbv1.Caller, ids []uint64, accept, returnAccepted bool, now time.Time) (decided, skipped int, err error) {
	// 1. งวด: ล็อกแบบแชร์ (บันทึกโพยพร้อมกันได้ ปิดรับ/ตรวจผลต้องรอ)
	var roundID uint64
	var roundStatus string
	err = tx.QueryRowContext(ctx, `SELECT r.id, r.status FROM owners o JOIN rounds r ON r.id = o.current_round_id
		WHERE o.id = ? FOR SHARE`, c.GetOwnerId()).Scan(&roundID, &roundStatus)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && roundStatus == "cancelled") {
		return 0, 0, rounds.ErrNoRound
	}
	if err != nil {
		return 0, 0, err
	}
	if roundStatus == "checked" {
		return 0, 0, status.Error(codes.FailedPrecondition, "ไม่สามารถรับหรือคืนโพยได้ เนื่องจากหวยงวดนี้ออกผลแล้ว")
	}

	// 2. ล็อกบรรทัดก่อนหัวโพย (ลำดับเดียวกับยกเลิกรายการ) แล้วเลือกใบที่เข้าเงื่อนไข
	marks, args := inArgs(ids)
	rows, err := tx.QueryContext(ctx, `SELECT ticket_id, user_id, bet_type_id, number, amount_effective, discount_amount, parent_discount_amount, is_reduced
		FROM ticket_lines WHERE ticket_id IN (`+marks+`) AND owner_id = ? AND round_id = ? ORDER BY id FOR UPDATE`,
		append(args, c.GetOwnerId(), roundID)...)
	if err != nil {
		return 0, 0, err
	}
	var lines []queueLine
	for rows.Next() {
		var l queueLine
		var eff, disc string
		var pdisc sql.NullString
		if err := rows.Scan(&l.ticketID, &l.userID, &l.key.BetType, &l.key.Number, &eff, &disc, &pdisc, &l.reduced); err != nil {
			rows.Close()
			return 0, 0, err
		}
		var perr error
		if l.eff, perr = money.Parse(eff); perr == nil {
			if l.disc, perr = money.Parse(disc); perr == nil {
				l.pdisc, perr = money.Parse(nullZero(pdisc))
			}
		}
		if perr != nil {
			rows.Close()
			return 0, 0, perr
		}
		lines = append(lines, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}
	// สถานะเดิมของใบที่จะเปลี่ยน: pending หรือ accepted (รวม edited)
	was := map[uint64]string{}
	trows, err := tx.QueryContext(ctx, `SELECT id, status, transfer_id IS NOT NULL FROM tickets WHERE id IN (`+marks+`) AND owner_id = ? AND round_id = ?
		ORDER BY id FOR UPDATE`, append(args, c.GetOwnerId(), roundID)...)
	if err != nil {
		return 0, 0, err
	}
	var transfers []uint64
	for trows.Next() {
		var id uint64
		var st string
		var tr bool
		if err := trows.Scan(&id, &st, &tr); err != nil {
			trows.Close()
			return 0, 0, err
		}
		switch {
		case st == "pending":
			was[id] = "pending"
		case !accept && returnAccepted && (st == "accepted" || st == "edited"):
			was[id] = "accepted"
		default:
			continue
		}
		if tr {
			transfers = append(transfers, id)
		}
	}
	trows.Close()
	if err := trows.Err(); err != nil {
		return 0, 0, err
	}
	decided, skipped = len(was), len(ids)-len(was)
	if decided == 0 {
		return 0, skipped, nil
	}

	// 3. ล็อกแถวยอดรวมของเลขที่เกี่ยวข้อง เรียงคีย์ (ลำดับเดียวกับบันทึกโพย ไม่เกิด deadlock)
	type agg struct{ acc, pend, red money.Cents }
	byKey := map[Key]*agg{}
	type mKey struct {
		user uint64
		bt   uint8
	}
	type mAgg struct {
		amount, disc, pdisc money.Cents
		lines               int
	}
	byMember := map[mKey]*mAgg{}
	var keyList []Line
	for _, l := range lines {
		from, ok := was[l.ticketID]
		if !ok {
			continue
		}
		a := byKey[l.key]
		if a == nil {
			a = &agg{}
			byKey[l.key] = a
			keyList = append(keyList, Line{Key: l.key})
		}
		red := money.Cents(0)
		if l.reduced {
			red = l.eff
		}
		// รับ = ย้ายจากรอยืนยันเข้ารับแล้ว (+ ยอดสมาชิก), คืนใบที่รับแล้ว = ออกจากรับแล้ว (- ยอดสมาชิก), คืนใบรอยืนยัน = ออกจากรอยืนยัน
		var sign money.Cents
		switch {
		case accept:
			a.acc, a.pend, a.red = a.acc+l.eff, a.pend-l.eff, a.red+red
			sign = 1
		case from == "accepted":
			a.acc, a.red = a.acc-l.eff, a.red-red
			sign = -1
		default:
			a.pend -= l.eff
		}
		if sign == 0 {
			continue
		}
		mk := mKey{l.userID, l.key.BetType}
		m := byMember[mk]
		if m == nil {
			m = &mAgg{}
			byMember[mk] = m
		}
		m.amount += sign * l.eff
		m.disc += sign * l.disc
		m.pdisc += sign * l.pdisc
		if accept {
			m.lines++
		}
	}
	keys := sortedKeys(keyList)
	used, err := loadUsed(ctx, tx, roundID, keys, true)
	if err != nil {
		return 0, 0, err
	}
	if len(used) != len(keys) {
		// แถวยอดรวมหาย (ไม่ควรเกิด เพราะสร้างตอนบันทึกโพย) สร้างแล้วล็อกใหม่ ยอดจะได้ไม่หาย
		if err := insertTotals(ctx, tx, roundID, keys); err != nil {
			return 0, 0, err
		}
		if _, err := loadUsed(ctx, tx, roundID, keys, true); err != nil {
			return 0, 0, err
		}
	}

	// 4. เปลี่ยนสถานะและยอดรวม
	ids2 := make([]uint64, 0, len(was))
	for id := range was {
		ids2 = append(ids2, id)
	}
	pmarks, pargs := inArgs(ids2)
	if accept {
		if _, err := tx.ExecContext(ctx, `UPDATE tickets SET status = 'accepted', updated_at = ?, updated_by_user_id = ? WHERE id IN (`+pmarks+`)`,
			append([]any{now, c.GetId()}, pargs...)...); err != nil {
			return 0, 0, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE ticket_lines SET status = 'accepted' WHERE ticket_id IN (`+pmarks+`)`, pargs...); err != nil {
			return 0, 0, err
		}
	} else {
		if _, err := tx.ExecContext(ctx, `UPDATE tickets SET status = 'returned', total_effective = 0, updated_at = ?, updated_by_user_id = ?
			WHERE id IN (`+pmarks+`)`, append([]any{now, c.GetId()}, pargs...)...); err != nil {
			return 0, 0, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE ticket_lines SET status = 'returned', amount_effective = 0, discount_amount = 0, payout_if_win = 0,
			parent_discount_amount = IF(parent_discount_amount IS NULL, NULL, 0), parent_payout_if_win = IF(parent_payout_if_win IS NULL, NULL, 0)
			WHERE ticket_id IN (`+pmarks+`)`, pargs...); err != nil {
			return 0, 0, err
		}
	}
	for _, k := range keys {
		a := byKey[k]
		if _, err := tx.ExecContext(ctx, `UPDATE round_number_totals
			SET accepted_amount = accepted_amount + ?, pending_amount = pending_amount + ?, reduced_amount = reduced_amount + ?
			WHERE round_id = ? AND bet_type_id = ? AND number = ?`,
			money.Format(a.acc), money.Format(a.pend), money.Format(a.red), roundID, k.BetType, k.Number); err != nil {
			return 0, 0, err
		}
	}
	for mk, m := range byMember {
		if _, err := tx.ExecContext(ctx, `INSERT INTO round_member_totals (round_id, user_id, bet_type_id, amount, discount_amount, parent_discount_amount, line_count)
			VALUES (?, ?, ?, ?, ?, ?, ?)
			ON DUPLICATE KEY UPDATE amount = amount + ?, discount_amount = discount_amount + ?, parent_discount_amount = parent_discount_amount + ?, line_count = line_count + ?`,
			roundID, mk.user, mk.bt, money.Format(m.amount), money.Format(m.disc), money.Format(m.pdisc), m.lines,
			money.Format(m.amount), money.Format(m.disc), money.Format(m.pdisc), m.lines); err != nil {
			return 0, 0, err
		}
	}
	// 5. คืนโพยที่รับมาจากการส่งผ่านเว็บ: แก้ฝั่งส่งหลังล็อกฝั่งรับครบแล้ว
	if !accept && len(transfers) > 0 {
		if err := rejectTransfers(ctx, tx, transfers, now); err != nil {
			return 0, 0, err
		}
	}
	return decided, skipped, nil
}

func uniqueIDs(in []uint64) []uint64 {
	seen := make(map[uint64]bool, len(in))
	out := make([]uint64, 0, len(in))
	for _, id := range in {
		if id != 0 && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

func inArgs(ids []uint64) (string, []any) {
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return strings.Repeat(",?", len(ids))[1:], args
}
