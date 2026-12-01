package bets

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	dbv1 "github.com/Roger-Rogue/ezcut-db/gen/ezcut/db/v1"
	"github.com/Roger-Rogue/ezcut-db/internal/ids"
	"github.com/Roger-Rogue/ezcut-db/internal/money"
	"github.com/Roger-Rogue/ezcut-db/internal/roles"
	"github.com/Roger-Rogue/ezcut-db/internal/rounds"
	"github.com/Roger-Rogue/ezcut-db/internal/store"
)

// CancelWindow ยกเลิกรายการได้ภายในเวลานี้หลังส่งโพย (ระบบเดิม 30 นาที)
const CancelWindow = 30 * time.Minute

// Service บริการหน้าแทงโพย
type Service struct {
	dbv1.UnimplementedBetServiceServer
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

// fail error ที่มี status อยู่แล้วคืนตามนั้น อย่างอื่นลง log แล้วคืนข้อความกลาง
func (s *Service) fail(op string, err error) error {
	if _, ok := status.FromError(err); ok {
		return err
	}
	s.log.Error("bet", "op", op, "error", err.Error())
	return errInternal
}

type pageCtx struct {
	m         *member
	round     *rounds.Row
	rates     map[uint8]Rate
	parentSet sql.NullInt64
	lim       Limits
	limRows   []limitRow
	limVer    string
	caps      map[uint8]money.Cents
	set       settings
}

// prepare สิ่งที่ทุกคำสั่งของหน้าแทงต้องใช้ (อ่านอย่างเดียว ไม่ล็อก)
func (s *Service) prepare(ctx context.Context, c *dbv1.Caller, memberID uint64) (*pageCtx, error) {
	if err := rounds.RequireUser(c); err != nil {
		return nil, err
	}
	m, err := target(ctx, s.db, c, memberID)
	if err != nil {
		return nil, err
	}
	p := &pageCtx{m: m}
	if p.round, err = rounds.LoadCurrent(ctx, s.db, c.GetOwnerId(), s.now()); err != nil {
		return nil, err
	}
	if p.round == nil {
		return nil, errNoRound
	}
	if p.rates, err = loadRates(ctx, s.db, m.RateSetID); err != nil {
		return nil, err
	}
	if len(p.rates) == 0 {
		return nil, errNoRate
	}
	if p.parentSet, err = parentRateSet(ctx, s.db, m); err != nil {
		return nil, err
	}
	if p.lim, p.limRows, p.limVer, err = loadLimits(ctx, s.db, p.round.ID); err != nil {
		return nil, err
	}
	if p.caps, err = loadCaps(ctx, s.db, c.GetOwnerId()); err != nil {
		return nil, err
	}
	if p.set, err = loadSettings(ctx, s.db, c.GetOwnerId()); err != nil {
		return nil, err
	}
	return p, nil
}

func (p *pageCtx) state(c *dbv1.Caller, used map[Key]money.Cents) State {
	member := isMemberRole(c.GetRole())
	return State{Used: used, Caps: p.caps, CheckCaps: member, BetClosed: !member && p.set.BetClosed}
}

// ------------------------------------------------------------------ GetBetPage

// GetBetPage ข้อมูลของหน้าแทงโพย
func (s *Service) GetBetPage(ctx context.Context, req *dbv1.GetBetPageRequest) (*dbv1.GetBetPageResponse, error) {
	c := req.GetCaller()
	p, err := s.prepare(ctx, c, req.GetMemberId())
	if err != nil {
		return nil, s.fail("page", err)
	}
	res := &dbv1.GetBetPageResponse{
		Round: p.round.Proto(c.GetRole(), s.now()), Member: p.m.ref(),
		RateVersion: rateVersion(p.m, p.parentSet), LimitVersion: p.limVer,
		CapDefault: map[uint32]string{}, CapByNumber: map[string]string{},
		QuickCells: p.set.QuickCells, QuickRowsPerColumn: p.set.QuickRowsPerC,
	}
	if res.SelectableMembers, err = selectable(ctx, s.db, c); err != nil {
		return nil, s.fail("page.members", err)
	}
	for bt := uint8(1); bt <= 10; bt++ {
		if r, ok := p.rates[bt]; ok {
			res.Rates = append(res.Rates, &dbv1.PayoutRate{BetType: uint32(bt), Pay: money.Format(r.Pay), DiscountPct: money.Format(r.Discount)})
		}
	}

	// เลขที่ยอดรับครบเพดานแล้ว = เลขเต็ม (ระบบเดิมเพิ่มเข้าเลขเต็มอัตโนมัติ)
	autoFull := map[Key]bool{}
	if len(p.caps) > 0 {
		rows, err := s.db.QueryContext(ctx, `SELECT bet_type_id, number, accepted_amount + pending_amount FROM round_number_totals
			WHERE round_id = ? AND accepted_amount + pending_amount > 0`, p.round.ID)
		if err != nil {
			return nil, s.fail("page.used", err)
		}
		for rows.Next() {
			var k Key
			var v string
			if err := rows.Scan(&k.BetType, &k.Number, &v); err != nil {
				rows.Close()
				return nil, s.fail("page.used", err)
			}
			capC, ok := p.caps[k.BetType]
			if !ok {
				continue
			}
			used, _ := money.Parse(v)
			if used >= capC && !p.lim.Closed[k] {
				autoFull[k] = true
			}
			if isMemberRole(c.GetRole()) {
				res.CapByNumber[k.String()] = money.Format(max(capC-used, 0))
			}
		}
		rows.Close()
	}
	if isMemberRole(c.GetRole()) {
		for bt, v := range p.caps {
			res.CapDefault[uint32(bt)] = money.Format(v)
		}
	}
	res.Limits = limitGroups(p.limRows, autoFull)

	sum := &dbv1.BetSummary{}
	var count, accepted int
	var returned, bet, pay sql.NullString
	err = s.db.QueryRowContext(ctx, `
		SELECT COUNT(*), IFNULL(SUM(status IN ('accepted','edited')), 0),
		       IFNULL(SUM(IF(status = 'returned', total_amount, 0)), 0), IFNULL(SUM(IF(status <> 'returned', total_effective, 0)), 0)
		FROM tickets WHERE round_id = ? AND user_id = ?`, p.round.ID, p.m.ID).Scan(&count, &accepted, &returned, &bet)
	if err == nil {
		err = s.db.QueryRowContext(ctx, `
			SELECT IFNULL(SUM(l.amount_effective - l.discount_amount), 0)
			FROM ticket_lines l JOIN tickets t ON t.id = l.ticket_id
			WHERE l.round_id = ? AND l.user_id = ? AND t.status <> 'returned'`, p.round.ID, p.m.ID).Scan(&pay)
	}
	if err != nil {
		return nil, s.fail("page.summary", err)
	}
	var live int
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tickets WHERE round_id = ? AND user_id = ? AND status <> 'returned'`, p.round.ID, p.m.ID).Scan(&live)
	sum.NextTicketNo, sum.TicketCount, sum.AcceptedCount = uint32(count+1), uint32(live), uint32(accepted)
	sum.Returned, sum.Bet, sum.Pay = fmt2(returned.String), fmt2(bet.String), fmt2(pay.String)
	res.Summary = sum
	return res, nil
}

func fmt2(s string) string {
	c, err := money.Parse(s)
	if err != nil {
		return "0.00"
	}
	return money.Format(c)
}

func limitGroups(rows []limitRow, autoFull map[Key]bool) []*dbv1.LimitGroup {
	type gk struct {
		bt    uint8
		kind  dbv1.LimitKind
		pct   string
		price string
	}
	idx := map[gk]*dbv1.LimitGroup{}
	var out []*dbv1.LimitGroup
	add := func(k gk, n string) {
		g, ok := idx[k]
		if !ok {
			g = &dbv1.LimitGroup{BetType: uint32(k.bt), Kind: k.kind, PayPct: k.pct, PayFixed: k.price}
			idx[k] = g
			out = append(out, g)
		}
		g.Numbers = append(g.Numbers, n)
	}
	for _, r := range rows {
		k := gk{bt: r.Key.BetType}
		switch r.Kind {
		case "closed":
			k.kind = dbv1.LimitKind_LIMIT_KIND_FULL
		case "watch":
			k.kind = dbv1.LimitKind_LIMIT_KIND_WATCH
		default:
			k.kind = dbv1.LimitKind_LIMIT_KIND_REDUCED
			if r.Price.Valid {
				k.price = fmt2(r.Price.String)
			} else {
				k.pct = "50.00"
				if r.Pct.Valid {
					k.pct = fmt2(r.Pct.String)
				}
			}
		}
		add(k, r.Key.Number)
	}
	for _, key := range sortedKeysOf(autoFull) {
		add(gk{bt: key.BetType, kind: dbv1.LimitKind_LIMIT_KIND_FULL}, key.Number)
	}
	return out
}

func sortedKeysOf(m map[Key]bool) []Key {
	lines := make([]Line, 0, len(m))
	for k := range m {
		lines = append(lines, Line{Key: k})
	}
	return sortedKeys(lines)
}

// ------------------------------------------------------------------ PreviewTicket

// PreviewTicket คำนวณรายการก่อนส่ง
func (s *Service) PreviewTicket(ctx context.Context, req *dbv1.PreviewTicketRequest) (*dbv1.PreviewTicketResponse, error) {
	c := req.GetCaller()
	lines, err := validateLines(req.GetLines())
	if err != nil {
		return nil, err
	}
	p, err := s.prepare(ctx, c, req.GetMemberId())
	if err != nil {
		return nil, s.fail("preview", err)
	}
	used, err := loadUsed(ctx, s.db, p.round.ID, sortedKeys(lines), false)
	if err != nil {
		return nil, s.fail("preview.used", err)
	}
	evals := Evaluate(lines, p.lim, p.state(c, used))
	res := &dbv1.PreviewTicketResponse{}
	var total int64
	for _, e := range evals {
		res.Lines = append(res.Lines, &dbv1.PreviewLine{Row: e.Row, BetType: uint32(e.Key.BetType), Number: e.Key.Number,
			Amount: money.Format(e.Amount * 100), Flag: dbv1.LineFlag(e.Flag), Note: e.Note})
		if e.Flag.Rejected() {
			res.RejectedCount++
		} else {
			total += e.Amount
		}
	}
	res.Total = money.Format(total * 100)
	if v := req.GetRateVersion(); v != "" && v != rateVersion(p.m, p.parentSet) {
		res.Notices = append(res.Notices, "ราคาจ่ายมีการเปลี่ยนแปลง")
	}
	if v := req.GetLimitVersion(); v != "" && v != p.limVer {
		res.Notices = append(res.Notices, "เลขอั้น หรือ เลขเต็ม มีการเปลี่ยนแปลง")
	}
	return res, nil
}

// ------------------------------------------------------------------ SaveTicket

var sourceName = map[dbv1.TicketSource]string{
	dbv1.TicketSource_TICKET_SOURCE_FAST: "fast", dbv1.TicketSource_TICKET_SOURCE_NEW: "new", dbv1.TicketSource_TICKET_SOURCE_SCAN: "scan",
}

var ticketStatus = map[string]dbv1.TicketStatus{
	"pending": dbv1.TicketStatus_TICKET_STATUS_PENDING, "accepted": dbv1.TicketStatus_TICKET_STATUS_ACCEPTED,
	"edited": dbv1.TicketStatus_TICKET_STATUS_EDITED, "returned": dbv1.TicketStatus_TICKET_STATUS_RETURNED,
}

var errDupRequest = errors.New("client_request_id ซ้ำ")

// SaveTicket บันทึกโพย
func (s *Service) SaveTicket(ctx context.Context, req *dbv1.SaveTicketRequest) (*dbv1.SaveTicketResponse, error) {
	c := req.GetCaller()
	lines, err := validateLines(req.GetLines())
	if err != nil {
		return nil, err
	}
	reqID := req.GetClientRequestId()
	if len(reqID) != 0 && len(reqID) != 16 {
		return nil, status.Error(codes.InvalidArgument, "client_request_id ต้องยาว 16 ไบต์")
	}
	source, ok := sourceName[req.GetSource()]
	if !ok {
		return nil, status.Error(codes.InvalidArgument, "ไม่ระบุที่มาของโพย")
	}
	if dup, err := s.findRequest(ctx, s.db, reqID, c); dup != nil || err != nil {
		return dup, s.failOrNil("save.dup", err)
	}
	p, err := s.prepare(ctx, c, req.GetMemberId())
	if err != nil {
		return nil, s.fail("save", err)
	}
	parentRates, err := loadRates(ctx, s.db, p.parentSet)
	if err != nil {
		return nil, s.fail("save.parent", err)
	}
	var raw any
	if r := req.GetRawInput(); len(r) > 0 && len(r) <= 64<<10 && json.Valid(r) {
		raw = string(r)
	}

	// สร้างแถวยอดรวมของเลขที่แทงให้ครบแล้ว commit ก่อน transaction บันทึกจะได้ล็อกแถวที่มีอยู่แล้วตามลำดับคีย์อย่างเดียว
	// (สร้างแถวใน transaction เดียวกับการล็อกทำให้บันทึกพร้อมกันแล้ว deadlock พบตอนทดสอบ 30 พ.ย. 2569)
	if err := store.InTxRetry(ctx, s.db, 3, func(tx *sql.Tx) error {
		return insertTotals(ctx, tx, p.round.ID, sortedKeys(lines))
	}); err != nil {
		return nil, s.fail("save.totals", err)
	}

	var res *dbv1.SaveTicketResponse
	// deadlock ที่ยังเหลือ (แทบไม่เกิด) ลองใหม่ได้ เพราะทุกอย่างอยู่ใน transaction
	err = store.InTxRetry(ctx, s.db, 3, func(tx *sql.Tx) error {
		var e error
		res, e = s.saveTx(ctx, tx, c, p, parentRates, lines, source, raw, reqID, req.GetOnlyAccepted(), req.GetExpectedAccepted())
		return e
	})
	if errors.Is(err, errDupRequest) {
		dup, err := s.findRequest(ctx, s.db, reqID, c)
		if dup != nil || err != nil {
			return dup, s.failOrNil("save.dup", err)
		}
		return nil, errInternal
	}
	if err != nil {
		return nil, s.fail("save.tx", err)
	}
	return res, nil
}

func (s *Service) failOrNil(op string, err error) error {
	if err == nil {
		return nil
	}
	return s.fail(op, err)
}

// findRequest โพยที่บันทึกด้วย client_request_id นี้แล้ว (nil = ยังไม่มี)
func (s *Service) findRequest(ctx context.Context, q Querier, reqID []byte, c *dbv1.Caller) (*dbv1.SaveTicketResponse, error) {
	if len(reqID) == 0 {
		return nil, nil
	}
	var id, userID, roundID uint64
	var st string
	var lines uint32
	err := q.QueryRowContext(ctx, `SELECT id, user_id, round_id, status, line_count FROM tickets WHERE client_request_id = ? AND owner_id = ?`, reqID, c.GetOwnerId()).
		Scan(&id, &userID, &roundID, &st, &lines)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	no, err := ticketNo(ctx, q, roundID, userID, id)
	if err != nil {
		return nil, err
	}
	return &dbv1.SaveTicketResponse{TicketId: id, TicketNo: no, Status: ticketStatus[st], SavedLines: lines, Duplicate: true}, nil
}

// insertTotals สร้างแถวยอดรวมของเลขที่ยังไม่มี (แถวที่มีแล้วไม่แตะ) keys เรียงตาม sortedKeys
func insertTotals(ctx context.Context, q Querier, roundID uint64, keys []Key) error {
	for start := 0; start < len(keys); start += 500 {
		end := min(start+500, len(keys))
		args := make([]any, 0, (end-start)*3)
		for _, k := range keys[start:end] {
			args = append(args, roundID, k.BetType, k.Number)
		}
		marks := strings.Repeat(",(?,?,?)", end-start)[1:]
		if _, err := q.ExecContext(ctx, `INSERT IGNORE INTO round_number_totals (round_id, bet_type_id, number) VALUES `+marks, args...); err != nil {
			return err
		}
	}
	return nil
}

func ticketNo(ctx context.Context, q Querier, roundID, userID, ticketID uint64) (uint32, error) {
	var n uint32
	err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM tickets WHERE round_id = ? AND user_id = ? AND id <= ?`, roundID, userID, ticketID).Scan(&n)
	return n, err
}

type saved struct {
	Eval
	v, pv  Values
	hasPV  bool
	lineID uint64
}

func (s *Service) saveTx(ctx context.Context, tx *sql.Tx, c *dbv1.Caller, p *pageCtx, parentRates map[uint8]Rate,
	lines []Line, source string, raw any, reqID []byte, onlyAccepted bool, expected uint32) (*dbv1.SaveTicketResponse, error) {
	now := s.now()

	// 1. งวด: ล็อกแบบแชร์ (คนอื่นบันทึกพร้อมกันได้ แต่ปิดรับ/ตรวจผลต้องรอ) แล้วเช็กกติกาด้วยค่าล่าสุด
	var r rounds.Row
	err := tx.QueryRowContext(ctx, `
		SELECT r.id, r.owner_id, r.period_date, r.close_at, r.auto_close, r.status, r.staff_can_bet, r.is_temp_closed, r.ai_scan_enabled
		FROM owners o JOIN rounds r ON r.id = o.current_round_id WHERE o.id = ? FOR SHARE`, c.GetOwnerId()).
		Scan(&r.ID, &r.OwnerID, &r.PeriodDate, &r.CloseAt, &r.AutoClose, &r.Status, &r.StaffCanBet, &r.TempClosed, &r.AIScan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNoRound
	}
	if err != nil {
		return nil, err
	}
	if r.ID != p.round.ID {
		return nil, roundClosed("งวดเปลี่ยนแล้ว กรุณาโหลดหน้าใหม่")
	}
	if ok, msg := rounds.CanBet(c.GetRole(), &r, now); !ok {
		return nil, roundClosed(msg)
	}

	// 2. เลขอั้น/เลขเต็มล่าสุด และล็อกแถวยอดรวมของเลขที่แทง เรียงตามคีย์ (ไม่เกิด deadlock)
	lim, _, _, err := loadLimits(ctx, tx, r.ID)
	if err != nil {
		return nil, err
	}
	// แถวยอดรวมสร้างไว้แล้วก่อนเข้า transaction (ensureTotals) ที่นี่ล็อกอย่างเดียว
	keys := sortedKeys(lines)
	used, err := loadUsed(ctx, tx, r.ID, keys, true)
	if err != nil {
		return nil, err
	}
	if len(used) != len(keys) {
		// แถวหายไประหว่างทาง (เช่น ถูกลบ) สร้างใหม่ในนี้แล้วล็อกอีกรอบ (ทางที่แทบไม่เกิด)
		if err := insertTotals(ctx, tx, r.ID, keys); err != nil {
			return nil, err
		}
		if used, err = loadUsed(ctx, tx, r.ID, keys, true); err != nil {
			return nil, err
		}
	}

	// 3. ตัดสิน
	evals := Evaluate(lines, lim, p.state(c, used))
	var keep []saved
	rejected := 0
	for _, e := range evals {
		if e.Flag.Rejected() {
			rejected++
			continue
		}
		keep = append(keep, saved{Eval: e})
	}
	if rejected > 0 && !onlyAccepted {
		return nil, errRejected
	}
	// เลือกส่งเฉพาะที่รับได้ แต่มีรายการเพิ่งเต็มหลังพรีวิว: ไม่ตัดทิ้งเงียบ ๆ ให้ผู้ใช้คำนวณใหม่ (พบตอนทดสอบ 30 พ.ย.)
	if onlyAccepted && expected > 0 && uint32(len(keep)) < expected {
		return nil, errRejected
	}
	if len(keep) == 0 {
		return nil, errNoneAccepted
	}

	// 4. สถานะ: เจ้าของ/พนักงานแทงให้ = รับแล้ว, สมาชิกแทงเอง = รอยืนยัน ยกเว้นตั้งรับอัตโนมัติ
	// (ค่าตั้งของเจ้าของมีผลกับสมาชิก ไม่มีผลกับสมาชิกย่อย เหมือนระบบเดิม)
	st := "pending"
	if !isMemberRole(c.GetRole()) || p.m.AutoAccept || (p.set.AutoAccept && p.m.Role == roles.Member) {
		st = "accepted"
	}

	// 5. คิดเงิน เขียนหัวโพย บรรทัด และยอดรวม
	var rid any
	if len(reqID) == 16 {
		rid = reqID
	}
	ticketID, err := writeTicket(ctx, tx, s.ids, &ticketWrite{
		roundID: r.ID, ownerID: c.GetOwnerId(), m: p.m, enteredBy: c.GetId(), source: source, status: st,
		rates: p.rates, parent: parentRates, parentSet: p.parentSet, keep: keep, keys: keys, raw: raw, reqID: rid, now: now,
	})
	if err != nil {
		return nil, err
	}
	no, err := ticketNo(ctx, tx, r.ID, p.m.ID, ticketID)
	if err != nil {
		return nil, err
	}
	return &dbv1.SaveTicketResponse{TicketId: ticketID, TicketNo: no, Status: ticketStatus[st], SavedLines: uint32(len(keep))}, nil
}

// ticketWrite โพย 1 ใบที่ตัดสินแล้ว (ใช้ร่วมกันระหว่างแทงโพยปกติ และโพยฝั่งรับของการส่งผ่านเว็บ)
type ticketWrite struct {
	roundID, ownerID uint64
	m                *member
	enteredBy        any // คนกรอก (NULL = โพยที่รับมาจากเว็บอื่น)
	source, status   string
	rates, parent    map[uint8]Rate
	parentSet        sql.NullInt64
	keep             []saved
	keys             []Key // เรียงแล้ว และล็อกแถวยอดรวมไว้แล้วใน transaction นี้
	raw, reqID       any
	transferID       any
	now              time.Time
}

// writeTicket คิดเงินแต่ละบรรทัด เขียนหัวโพย บรรทัด แล้วปรับยอดรวมต่อเลข/ต่อสมาชิก (เฉพาะโพยที่รับแล้ว) ใน transaction ของผู้เรียก
func writeTicket(ctx context.Context, tx *sql.Tx, gen *ids.Generator, w *ticketWrite) (uint64, error) {
	var err error
	var total int64
	for i := range w.keep {
		k := &w.keep[i]
		rate, ok := w.rates[k.Key.BetType]
		if !ok {
			return 0, status.Error(codes.FailedPrecondition, fmt.Sprintf("ยังไม่ได้ตั้งราคาจ่ายของ %s", typeName[k.Key.BetType]))
		}
		if k.v, err = Compute(k.Amount, rate, k.Reduced); err != nil {
			return 0, status.Error(codes.InvalidArgument, fmt.Sprintf("ช่องที่ %d: ยอดใหญ่เกินไป", k.Row+1))
		}
		if pr, ok := w.parent[k.Key.BetType]; ok {
			if k.pv, err = Compute(k.Amount, pr, k.Reduced); err != nil {
				return 0, status.Error(codes.InvalidArgument, fmt.Sprintf("ช่องที่ %d: ยอดใหญ่เกินไป", k.Row+1))
			}
			k.hasPV = true
		}
		k.lineID = gen.Next()
		total += k.Amount
	}
	if total > maxAmountBaht {
		return 0, status.Error(codes.InvalidArgument, "ยอดรวมของโพยใหญ่เกินไป")
	}

	// หัวโพย + บรรทัด
	ticketID := gen.Next()
	parentSet := any(nil)
	if w.parentSet.Valid {
		parentSet = w.parentSet.Int64
	}
	st := w.status
	totalStr := money.Format(total * 100)
	_, err = tx.ExecContext(ctx, `INSERT INTO tickets (id, round_id, owner_id, user_id, entered_by_user_id, source, status,
		rate_set_id, parent_rate_set_id, line_count, total_amount, total_effective, raw_input, client_request_id, transfer_id, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		ticketID, w.roundID, w.ownerID, w.m.ID, w.enteredBy, w.source, st, w.m.RateSetID.Int64, parentSet, len(w.keep), totalStr, totalStr,
		w.raw, w.reqID, w.transferID, w.now)
	var me *mysql.MySQLError
	if errors.As(err, &me) && me.Number == 1062 {
		return 0, errDupRequest
	}
	if err != nil {
		return 0, err
	}
	for start := 0; start < len(w.keep); start += 300 {
		end := min(start+300, len(w.keep))
		var b strings.Builder
		args := make([]any, 0, (end-start)*23)
		for i, k := range w.keep[start:end] {
			if i > 0 {
				b.WriteString(",")
			}
			b.WriteString("(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,0,0)")
			amount := money.Format(k.Amount * 100)
			var mode, pct any
			if k.Reduced != nil {
				if k.Reduced.Fixed {
					mode, pct = "baht", "100.00"
				} else {
					mode, pct = "percent", money.Format(k.Reduced.Pct)
				}
			}
			var ppay, pdisc, pdiscAmt, ppayout any
			if k.hasPV {
				ppay, pdisc, pdiscAmt, ppayout = money.Format(k.pv.PayRate), money.Format(k.pv.Discount), money.Format(k.pv.DiscAmt), money.Format(k.pv.Payout)
			}
			args = append(args, k.lineID, ticketID, w.roundID, w.ownerID, w.m.ID, st, k.Row+1, k.Key.BetType, k.Key.Number,
				amount, amount, k.Reduced != nil, mode, pct,
				money.Format(k.v.PayRate), money.Format(k.v.Discount), money.Format(k.v.DiscAmt), money.Format(k.v.Payout),
				ppay, pdisc, pdiscAmt, ppayout)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO ticket_lines (id, ticket_id, round_id, owner_id, user_id, status, entry_no,
			bet_type_id, number, amount, amount_effective, is_reduced, reduced_mode, reduced_pay_pct,
			pay_rate, discount_pct, discount_amount, payout_if_win,
			parent_pay_rate, parent_discount_pct, parent_discount_amount, parent_payout_if_win, is_win, is_changed) VALUES `+b.String(), args...); err != nil {
			return 0, err
		}
	}

	// ยอดรวมต่อเลข และต่อสมาชิก (เฉพาะโพยที่รับแล้ว)
	type agg struct {
		amount, reduced int64
		lines           int
	}
	byKey := map[Key]*agg{}
	type mAgg struct {
		amount, disc, pdisc int64
		lines               int
	}
	byType := map[uint8]*mAgg{}
	for _, k := range w.keep {
		a := byKey[k.Key]
		if a == nil {
			a = &agg{}
			byKey[k.Key] = a
		}
		a.amount += k.Amount * 100
		if k.Reduced != nil {
			a.reduced += k.Amount * 100
		}
		a.lines++
		m := byType[k.Key.BetType]
		if m == nil {
			m = &mAgg{}
			byType[k.Key.BetType] = m
		}
		m.amount += k.Amount * 100
		m.disc += k.v.DiscAmt
		m.pdisc += k.pv.DiscAmt
		m.lines++
	}
	for _, key := range w.keys {
		a := byKey[key]
		if a == nil {
			continue
		}
		acc, pend, red := int64(0), a.amount, int64(0)
		if st == "accepted" {
			acc, pend, red = a.amount, 0, a.reduced
		}
		if _, err := tx.ExecContext(ctx, `UPDATE round_number_totals
			SET accepted_amount = accepted_amount + ?, pending_amount = pending_amount + ?, reduced_amount = reduced_amount + ?, line_count = line_count + ?
			WHERE round_id = ? AND bet_type_id = ? AND number = ?`,
			money.Format(acc), money.Format(pend), money.Format(red), a.lines, w.roundID, key.BetType, key.Number); err != nil {
			return 0, err
		}
	}
	if st == "accepted" {
		for bt := uint8(1); bt <= 10; bt++ {
			m := byType[bt]
			if m == nil {
				continue
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO round_member_totals (round_id, user_id, bet_type_id, amount, discount_amount, parent_discount_amount, line_count)
				VALUES (?, ?, ?, ?, ?, ?, ?)
				ON DUPLICATE KEY UPDATE amount = amount + ?, discount_amount = discount_amount + ?, parent_discount_amount = parent_discount_amount + ?, line_count = line_count + ?`,
				w.roundID, w.m.ID, bt, money.Format(m.amount), money.Format(m.disc), money.Format(m.pdisc), m.lines,
				money.Format(m.amount), money.Format(m.disc), money.Format(m.pdisc), m.lines); err != nil {
				return 0, err
			}
		}
	}
	return ticketID, nil
}

// ------------------------------------------------------------------ ListEnteredLines

// ListEnteredLines รายการที่แทงแล้วในงวดปัจจุบัน
func (s *Service) ListEnteredLines(ctx context.Context, req *dbv1.ListEnteredLinesRequest) (*dbv1.ListEnteredLinesResponse, error) {
	c := req.GetCaller()
	if err := rounds.RequireUser(c); err != nil {
		return nil, err
	}
	m, err := target(ctx, s.db, c, req.GetMemberId())
	if err != nil {
		return nil, s.fail("lines", err)
	}
	now := s.now()
	r, err := rounds.LoadCurrent(ctx, s.db, c.GetOwnerId(), now)
	if err != nil {
		return nil, s.fail("lines.round", err)
	}
	res := &dbv1.ListEnteredLinesResponse{}
	if r == nil {
		return res, nil
	}
	// ใบที่ ของแต่ละโพยตามลำดับที่ส่ง
	nos := map[uint64]uint32{}
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM tickets WHERE round_id = ? AND user_id = ? ORDER BY id`, r.ID, m.ID)
	if err != nil {
		return nil, s.fail("lines.tickets", err)
	}
	for rows.Next() {
		var id uint64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, s.fail("lines.tickets", err)
		}
		nos[id] = uint32(len(nos) + 1)
	}
	rows.Close()

	rows, err = s.db.QueryContext(ctx, `
		SELECT l.id, l.ticket_id, l.bet_type_id, l.number, l.amount, l.amount_effective, l.discount_pct, l.pay_rate,
		       l.is_reduced, l.reduced_mode, l.reduced_pay_pct, l.is_changed, t.status, t.created_at
		FROM ticket_lines l JOIN tickets t ON t.id = l.ticket_id
		WHERE l.round_id = ? AND l.user_id = ? ORDER BY l.ticket_id DESC, l.entry_no DESC, l.id DESC`, r.ID, m.ID)
	if err != nil {
		return nil, s.fail("lines", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			l                      dbv1.EnteredLine
			amount, eff, disc, pay string
			reduced, changed       bool
			mode, pct              sql.NullString
			tstatus                string
			created                time.Time
		)
		if err := rows.Scan(&l.Id, &l.TicketId, &l.BetType, &l.Number, &amount, &eff, &disc, &pay, &reduced, &mode, &pct, &changed, &tstatus, &created); err != nil {
			return nil, s.fail("lines", err)
		}
		amountC, _ := money.Parse(amount)
		effC, _ := money.Parse(eff)
		discP, _ := money.Parse(disc)
		payC, _ := money.Parse(pay)
		var red *Reduced
		if reduced && mode.String == "percent" {
			pc, _ := money.Parse(pct.String)
			red = &Reduced{Pct: pc}
		}
		discAmt, _ := money.Percent(amountC, discP)
		cancelled := tstatus == "returned" || (changed && effC == 0)
		l.TicketNo = nos[l.TicketId]
		l.Amount, l.Discount, l.Pay, l.Reduced = money.Format(amountC), money.Format(discAmt), money.Format(EffectivePay(payC, red)), reduced
		l.CreatedAt = created.In(store.Bangkok).Format(time.RFC3339)
		switch {
		case cancelled:
			l.Status = dbv1.EnteredLineStatus_ENTERED_LINE_STATUS_CANCELLED
		case tstatus == "pending":
			l.Status = dbv1.EnteredLineStatus_ENTERED_LINE_STATUS_PENDING
		default:
			l.Status = dbv1.EnteredLineStatus_ENTERED_LINE_STATUS_ACCEPTED
		}
		l.Cancellable = !cancelled && now.Before(created.Add(CancelWindow)) && now.Before(r.CloseAt) && (r.Status == "open" || r.Status == "closed")
		res.Lines = append(res.Lines, &l)
	}
	return res, s.failOrNil("lines", rows.Err())
}

// ------------------------------------------------------------------ CancelLine

// CancelLine ยกเลิกรายการ
func (s *Service) CancelLine(ctx context.Context, req *dbv1.CancelLineRequest) (*dbv1.CancelLineResponse, error) {
	c := req.GetCaller()
	if err := rounds.RequireUser(c); err != nil {
		return nil, err
	}
	now := s.now()
	err := store.InTxRetry(ctx, s.db, 3, func(tx *sql.Tx) error {
		var (
			ticketID, userID, roundID     uint64
			bt                            uint8
			number, eff, discAmt, tstatus string
			pdiscAmt                      sql.NullString
			reduced, changed              bool
			created, closeAt              time.Time
			roundStatus                   string
		)
		// ล็อกบรรทัด + หัวโพย งวดล็อกแบบแชร์ (เดิม FOR UPDATE ทั้ง join ล็อกแถวงวดแบบ X ขวางการบันทึกโพยทั้งเว็บ)
		err := tx.QueryRowContext(ctx, `
			SELECT l.ticket_id, l.user_id, l.round_id, l.bet_type_id, l.number, l.amount_effective, l.discount_amount, l.parent_discount_amount,
			       l.is_reduced, l.is_changed, t.status, t.created_at, r.close_at, r.status
			FROM ticket_lines l JOIN tickets t ON t.id = l.ticket_id JOIN rounds r ON r.id = l.round_id
			WHERE l.id = ? AND l.owner_id = ? FOR UPDATE OF l, t FOR SHARE OF r`, req.GetLineId(), c.GetOwnerId()).
			Scan(&ticketID, &userID, &roundID, &bt, &number, &eff, &discAmt, &pdiscAmt, &reduced, &changed, &tstatus, &created, &closeAt, &roundStatus)
		if errors.Is(err, sql.ErrNoRows) {
			return status.Error(codes.NotFound, "ไม่พบรายการ")
		}
		if err != nil {
			return err
		}
		if _, err := target(ctx, tx, c, userID); err != nil {
			return err
		}
		effC, _ := money.Parse(eff)
		switch {
		case tstatus == "returned":
			return status.Error(codes.FailedPrecondition, "โพยนี้ถูกคืนแล้ว")
		case changed && effC == 0:
			return status.Error(codes.FailedPrecondition, "รายการนี้ยกเลิกไปแล้ว")
		case !now.Before(created.Add(CancelWindow)):
			return status.Error(codes.FailedPrecondition, "ไม่สามารถยกเลิกได้ เนื่องจากเกินเวลาที่กำหนดแล้ว")
		case !now.Before(closeAt):
			return status.Error(codes.FailedPrecondition, "ไม่สามารถยกเลิกได้ เนื่องจากเลยเวลาปิดรับแล้ว")
		case roundStatus != "open" && roundStatus != "closed":
			// ระบบเดิมไม่เช็กสถานะงวด (พบตอนทดสอบ 30 พ.ย.): ตรวจผลแล้วห้ามแก้ยอด
			return status.Error(codes.FailedPrecondition, "ไม่สามารถยกเลิกได้ เนื่องจากหวยงวดนี้ออกผลแล้ว")
		}
		if _, err := tx.ExecContext(ctx, `UPDATE ticket_lines SET amount_effective = 0, discount_amount = 0, payout_if_win = 0,
			parent_discount_amount = IF(parent_discount_amount IS NULL, NULL, 0), parent_payout_if_win = IF(parent_payout_if_win IS NULL, NULL, 0),
			is_changed = 1 WHERE id = ?`, req.GetLineId()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tickets SET total_effective = total_effective - ?, updated_at = ?, updated_by_user_id = ? WHERE id = ?`,
			eff, now, c.GetId(), ticketID); err != nil {
			return err
		}
		acc, pend, red := "0", eff, "0"
		if tstatus != "pending" {
			acc, pend = eff, "0"
			if reduced {
				red = eff
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE round_number_totals SET accepted_amount = accepted_amount - ?, pending_amount = pending_amount - ?,
			reduced_amount = reduced_amount - ? WHERE round_id = ? AND bet_type_id = ? AND number = ?`, acc, pend, red, roundID, bt, number); err != nil {
			return err
		}
		if tstatus != "pending" {
			if _, err := tx.ExecContext(ctx, `UPDATE round_member_totals SET amount = amount - ?, discount_amount = discount_amount - ?,
				parent_discount_amount = parent_discount_amount - ? WHERE round_id = ? AND user_id = ? AND bet_type_id = ?`,
				eff, discAmt, nullZero(pdiscAmt), roundID, userID, bt); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, s.fail("cancel", err)
	}
	return &dbv1.CancelLineResponse{}, nil
}

func nullZero(s sql.NullString) string {
	if s.Valid {
		return s.String
	}
	return "0"
}
