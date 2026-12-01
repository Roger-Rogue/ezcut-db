// Package tickets ดูโพย ใบโพย ยอดรายคน สรุปตามประเภท และรับ/คืนโพยทั้งใบ (ezcut.db.v1.TicketService)
//
// สูตรตาม view v_ticket_list_sumary_report_base และ applyAgentRate* ของระบบเดิม (อ่านล่าสุด 1 ธ.ค. 2569 commit 435db7f):
//
//	แทง = SUM(amount) ทุกบรรทัดทุกสถานะ, รับ/ส่วนลด/ถูก นับเฉพาะโพยรับแล้ว (accepted / edited)
//	ถูก = payout_if_win ของบรรทัดที่ is_win (คิดเลขอั้นไว้แล้วตอนบันทึก)
//	ราคาเอเย่นต์ = parent_discount_amount / parent_payout_if_win (สมาชิกย่อยที่มีราคาเอเย่นต์ตอนบันทึก)
package tickets

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	dbv1 "github.com/Roger-Rogue/ezcut-db/gen/ezcut/db/v1"
	"github.com/Roger-Rogue/ezcut-db/internal/access"
	"github.com/Roger-Rogue/ezcut-db/internal/bets"
	"github.com/Roger-Rogue/ezcut-db/internal/money"
	"github.com/Roger-Rogue/ezcut-db/internal/rounds"
	"github.com/Roger-Rogue/ezcut-db/internal/store"
)

// Perm สิทธิ์พนักงานของหน้าดูโพย (menus.code ticket)
const Perm = "ticket"

var (
	errInternal = status.Error(codes.Internal, "ระบบมีปัญหา!! โปรดกลับมาใช้อีกครั้งภายหลัง")
	errNotFound = status.Error(codes.NotFound, "โพยไม่ถูกต้อง")
	errNoMember = status.Error(codes.NotFound, "ไม่พบสมาชิก")
	errNoRound  = func() error {
		const msg = "ยังไม่มีหวยงวดปัจจุบัน"
		st, err := status.New(codes.FailedPrecondition, msg).WithDetails(&errdetails.ErrorInfo{Reason: "ROUND_CLOSED", Domain: "ezcut-db"})
		if err != nil {
			return status.Error(codes.FailedPrecondition, msg)
		}
		return st.Err()
	}()
)

// Service บริการดูโพย
type Service struct {
	dbv1.UnimplementedTicketServiceServer
	db  *sql.DB
	log *slog.Logger
	now func() time.Time
}

// New สร้างบริการ
func New(db *sql.DB, log *slog.Logger) *Service {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{db: db, log: log, now: func() time.Time { return time.Now().In(store.Bangkok) }}
}

func (s *Service) fail(op string, err error) error {
	if _, ok := status.FromError(err); ok {
		return err
	}
	s.log.Error("tickets", "op", op, "error", err.Error())
	return errInternal
}

// ------------------------------------------------------------------ ผู้ดูและขอบเขต

func isAdmin(c *dbv1.Caller) bool {
	return c.GetRole() == dbv1.Role_ROLE_OWNER || c.GetRole() == dbv1.Role_ROLE_STAFF
}

// viewer ตรวจว่าเป็นผู้ใช้ของเว็บ และพนักงานต้องมีสิทธิ์ ticket
func viewer(c *dbv1.Caller) error {
	if err := rounds.RequireUser(c); err != nil {
		return err
	}
	if isAdmin(c) && !access.Has(c, Perm) {
		return access.ErrDenied
	}
	return nil
}

type user struct {
	id         uint64
	code, name string
	parent     uint64
}

func (u *user) ref() *dbv1.MemberRef { return &dbv1.MemberRef{Id: u.id, Code: u.code, Name: u.name} }

func (s *Service) loadUser(ctx context.Context, ownerID, id uint64) (*user, error) {
	u := &user{}
	var parent sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT id, code, name, parent_id FROM users WHERE id = ? AND owner_id = ?`, id, ownerID).
		Scan(&u.id, &u.code, &u.name, &parent)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNoMember
	}
	u.parent = uint64(parent.Int64)
	return u, err
}

func (s *Service) children(ctx context.Context, ownerID, parentID uint64) ([]uint64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM users WHERE owner_id = ? AND parent_id = ? ORDER BY code`, ownerID, parentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	// ไม่มีลูกข่าย = slice ว่าง (ห้าม nil: loadTickets ถือว่า nil = ทั้งเว็บ)
	out := []uint64{}
	for rows.Next() {
		var id uint64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// canSee ผู้เรียกดูโพยของคนนี้ได้ไหม (เจ้าของ/พนักงาน = ทุกคนในเว็บ, สมาชิก = ตัวเองและสมาชิกย่อย, สมาชิกย่อย = ตัวเอง)
func canSee(c *dbv1.Caller, u *user) bool {
	return isAdmin(c) || u.id == c.GetId() || (c.GetRole() == dbv1.Role_ROLE_MEMBER && u.parent == c.GetId())
}

// round งวดที่ขอ (0 = งวดปัจจุบัน) ต้องเป็นของเว็บผู้เรียก
func (s *Service) round(ctx context.Context, ownerID, id uint64) (*rounds.Row, error) {
	if id == 0 {
		r, err := rounds.LoadCurrent(ctx, s.db, ownerID, s.now())
		if err != nil {
			return nil, err
		}
		if r == nil {
			return nil, errNoRound
		}
		return r, nil
	}
	var r rounds.Row
	err := s.db.QueryRowContext(ctx, `SELECT id, owner_id, period_date, close_at, auto_close, status, staff_can_bet, is_temp_closed, ai_scan_enabled
		FROM rounds WHERE id = ? AND owner_id = ?`, id, ownerID).
		Scan(&r.ID, &r.OwnerID, &r.PeriodDate, &r.CloseAt, &r.AutoClose, &r.Status, &r.StaffCanBet, &r.TempClosed, &r.AIScan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "ไม่พบงวดนี้")
	}
	return &r, err
}

// ------------------------------------------------------------------ เงิน

// sums ยอดดิบของโพย/คน ทั้งราคาของตัวเองและราคาเอเย่นต์
type sums struct {
	bet, acc, disc, win, pdisc, pwin money.Cents
}

func (a *sums) add(b sums) {
	a.bet += b.bet
	a.acc += b.acc
	a.disc += b.disc
	a.win += b.win
	a.pdisc += b.pdisc
	a.pwin += b.pwin
}

// priced ยอดตามราคาที่ใช้แสดง agent = ใช้ราคาเอเย่นต์
func (a sums) priced(agent bool) sums {
	if agent {
		a.disc, a.win = a.pdisc, a.pwin
	}
	return a
}

func (a sums) proto() *dbv1.Amounts {
	net := a.acc - a.disc
	return &dbv1.Amounts{Bet: money.Format(a.bet), Accepted: money.Format(a.acc), Net: money.Format(net), Win: money.Format(a.win),
		Summary: money.Format(net - a.win)}
}

func scanSums(dst *sums, vals ...string) error {
	ptrs := []*money.Cents{&dst.bet, &dst.acc, &dst.disc, &dst.win, &dst.pdisc, &dst.pwin}
	for i, v := range vals {
		c, err := money.Parse(v)
		if err != nil {
			return err
		}
		*ptrs[i] = c
	}
	return nil
}

// คอลัมน์ยอดจาก ticket_lines ใช้สถานะของบรรทัด (ตรงกับหัวโพยเสมอ: บันทึก/รับ/คืนเปลี่ยนพร้อมกัน)
// รวมจากบรรทัดของงวดก่อนแล้วค่อย join หัวโพย เร็วกว่า join ทีละใบเกือบเท่าตัว (งวด 98,000 บรรทัด 0.94 → 0.52 วินาที)
const lineSums = `SUM(amount) AS s1,
	SUM(IF(status IN ('accepted','edited'), amount_effective, 0)) AS s2,
	SUM(IF(status IN ('accepted','edited'), discount_amount, 0)) AS s3,
	SUM(IF(status IN ('accepted','edited') AND is_win = 1, payout_if_win, 0)) AS s4,
	SUM(IF(status IN ('accepted','edited'), IFNULL(parent_discount_amount, discount_amount), 0)) AS s5,
	SUM(IF(status IN ('accepted','edited') AND is_win = 1, IFNULL(parent_payout_if_win, payout_if_win), 0)) AS s6`

var ticketStatus = map[string]dbv1.TicketStatus{
	"pending": dbv1.TicketStatus_TICKET_STATUS_PENDING, "accepted": dbv1.TicketStatus_TICKET_STATUS_ACCEPTED,
	"edited": dbv1.TicketStatus_TICKET_STATUS_EDITED, "returned": dbv1.TicketStatus_TICKET_STATUS_RETURNED,
}

func iso(t time.Time) string { return t.In(store.Bangkok).Format(time.RFC3339) }

func inArgs(ids []uint64) (string, []any) {
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return strings.Repeat(",?", len(ids))[1:], args
}

// ------------------------------------------------------------------ ListTickets

type ticketAgg struct {
	id, userID uint64
	no         uint32
	status     string
	created    time.Time
	updated    sql.NullTime
	code, name string
	parent     uint64
	sums
}

// loadTickets ยอดต่อใบของงวด users ว่าง = ทั้งเว็บ (ใบที่นับทุกใบของคนนั้นในงวดเสมอ)
func (s *Service) loadTickets(ctx context.Context, ownerID, roundID uint64, users []uint64, query string) ([]ticketAgg, error) {
	lineCond, tCond := "", ""
	var userArgs []any
	if users != nil {
		if len(users) == 0 {
			return nil, nil
		}
		marks, a := inArgs(users)
		lineCond, tCond, userArgs = ` AND user_id IN (`+marks+`)`, ` AND t.user_id IN (`+marks+`)`, a
	}
	q := `SELECT t.id, t.user_id, u.code, u.name, u.parent_id, t.status, t.created_at, t.updated_at,
			ROW_NUMBER() OVER (PARTITION BY t.user_id ORDER BY t.id), a.s1, a.s2, a.s3, a.s4, a.s5, a.s6
		FROM tickets t JOIN users u ON u.id = t.user_id
		JOIN (SELECT ticket_id, ` + lineSums + ` FROM ticket_lines WHERE round_id = ? AND owner_id = ?` + lineCond + ` GROUP BY ticket_id) a
			ON a.ticket_id = t.id
		WHERE t.round_id = ? AND t.owner_id = ?` + tCond
	args := append([]any{roundID, ownerID}, userArgs...)
	args = append(append(args, roundID, ownerID), userArgs...)
	if query = strings.TrimSpace(query); query != "" {
		like := "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(query) + "%"
		q += ` AND (u.code LIKE ? OR u.name LIKE ?)`
		args = append(args, like, like)
	}
	q += ` ORDER BY t.id DESC`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ticketAgg
	for rows.Next() {
		var t ticketAgg
		var parent sql.NullInt64
		var v [6]string
		if err := rows.Scan(&t.id, &t.userID, &t.code, &t.name, &parent, &t.status, &t.created, &t.updated, &t.no,
			&v[0], &v[1], &v[2], &v[3], &v[4], &v[5]); err != nil {
			return nil, err
		}
		if err := scanSums(&t.sums, v[:]...); err != nil {
			return nil, err
		}
		t.parent = uint64(parent.Int64)
		out = append(out, t)
	}
	return out, rows.Err()
}

func (t *ticketAgg) row(agent bool) *dbv1.TicketRow {
	r := &dbv1.TicketRow{Id: t.id, TicketNo: t.no, Member: &dbv1.MemberRef{Id: t.userID, Code: t.code, Name: t.name},
		Status: ticketStatus[t.status], Amounts: t.priced(agent).proto(), SentAt: iso(t.created)}
	when := t.created
	if t.updated.Valid {
		when = t.updated.Time
	}
	switch t.status {
	case "accepted", "edited":
		r.AcceptedAt = iso(when)
	case "returned":
		r.ReturnedAt = iso(when)
	}
	return r
}

// targets คนที่จะดูโพย + ใช้ราคาเอเย่นต์กับสมาชิกย่อยไหม (nil = ทั้งเว็บ)
func (s *Service) targets(ctx context.Context, c *dbv1.Caller, memberID, agentID uint64, subsOnly, withSubs bool) ([]uint64, bool, error) {
	owner := c.GetOwnerId()
	if agentID != 0 {
		a, err := s.loadUser(ctx, owner, agentID)
		if err != nil {
			return nil, false, err
		}
		if !isAdmin(c) && a.id != c.GetId() {
			return nil, false, access.ErrDenied
		}
		subs, err := s.children(ctx, owner, a.id)
		return append([]uint64{a.id}, subs...), true, err
	}
	if isAdmin(c) {
		if memberID == 0 {
			return nil, true, nil
		}
		if _, err := s.loadUser(ctx, owner, memberID); err != nil {
			return nil, false, err
		}
		return []uint64{memberID}, true, nil
	}
	me := c.GetId()
	if c.GetRole() == dbv1.Role_ROLE_MEMBER && (subsOnly || withSubs) {
		subs, err := s.children(ctx, owner, me)
		if withSubs {
			subs = append([]uint64{me}, subs...)
		}
		return subs, false, err
	}
	if memberID == 0 || memberID == me {
		return []uint64{me}, false, nil
	}
	u, err := s.loadUser(ctx, owner, memberID)
	if err != nil {
		return nil, false, err
	}
	if !canSee(c, u) {
		return nil, false, access.ErrDenied
	}
	return []uint64{u.id}, false, nil
}

// ListTickets รายการโพยของงวด
func (s *Service) ListTickets(ctx context.Context, req *dbv1.ListTicketsRequest) (*dbv1.ListTicketsResponse, error) {
	c := req.GetCaller()
	if err := viewer(c); err != nil {
		return nil, err
	}
	r, err := s.round(ctx, c.GetOwnerId(), req.GetRoundId())
	if err != nil {
		return nil, s.fail("list.round", err)
	}
	users, agentPrice, err := s.targets(ctx, c, req.GetMemberId(), req.GetAgentId(), req.GetSubsOnly(), req.GetWithSubs())
	if err != nil {
		return nil, s.fail("list.targets", err)
	}
	query := ""
	if isAdmin(c) {
		query = req.GetQuery()
	}
	list, err := s.loadTickets(ctx, c.GetOwnerId(), r.ID, users, query)
	if err != nil {
		return nil, s.fail("list", err)
	}
	no := strings.TrimLeft(strings.TrimSpace(req.GetTicketNo()), "0")
	res := &dbv1.ListTicketsResponse{Round: r.Proto(c.GetRole(), s.now())}
	var total sums
	for i := range list {
		t := &list[i]
		if req.GetReturnedOnly() && t.status != "returned" {
			continue
		}
		if no != "" && strings.TrimSpace(req.GetTicketNo()) != "" {
			idStr := uintString(t.id)
			// ใบที่ตรงตัว หรือเลขโพย (id ยาว) เต็ม / ท้ายตั้งแต่ 6 หลัก
			if uintString(uint64(t.no)) != no && idStr != no && !(len(no) >= 6 && strings.HasSuffix(idStr, no)) {
				continue
			}
		}
		agent := agentPrice && t.parent != 0
		res.Rows = append(res.Rows, t.row(agent))
		total.add(t.priced(agent))
	}
	res.Total = total.proto()
	return res, nil
}

func uintString(v uint64) string { return strconv.FormatUint(v, 10) }

// ------------------------------------------------------------------ ListByPerson

type personAgg struct {
	userID            uint64
	tickets, accepted uint32
	edited, returned  bool
	sums
}

// ListByPerson ยอดรายคนของงวด
func (s *Service) ListByPerson(ctx context.Context, req *dbv1.ListByPersonRequest) (*dbv1.ListByPersonResponse, error) {
	c := req.GetCaller()
	if err := viewer(c); err != nil {
		return nil, err
	}
	r, err := s.round(ctx, c.GetOwnerId(), req.GetRoundId())
	if err != nil {
		return nil, s.fail("person.round", err)
	}
	owner := c.GetOwnerId()
	var users []uint64 // nil = ทั้งเว็บ
	agentPrice := isAdmin(c)
	switch {
	case req.GetAgentId() != 0:
		a, err := s.loadUser(ctx, owner, req.GetAgentId())
		if err != nil {
			return nil, s.fail("person.agent", err)
		}
		if !isAdmin(c) && a.id != c.GetId() {
			return nil, access.ErrDenied
		}
		subs, err := s.children(ctx, owner, a.id)
		if err != nil {
			return nil, s.fail("person.subs", err)
		}
		users = append([]uint64{a.id}, subs...)
	case isAdmin(c):
	case c.GetRole() == dbv1.Role_ROLE_MEMBER:
		subs, err := s.children(ctx, owner, c.GetId())
		if err != nil {
			return nil, s.fail("person.subs", err)
		}
		users = append([]uint64{c.GetId()}, subs...)
	default:
		users = []uint64{c.GetId()}
	}
	q := `SELECT user_id, COUNT(DISTINCT ticket_id), COUNT(DISTINCT IF(status IN ('accepted','edited'), ticket_id, NULL)),
			MAX(status = 'edited'), MAX(status = 'returned'), ` + lineSums + `
		FROM ticket_lines WHERE round_id = ? AND owner_id = ?`
	args := []any{r.ID, owner}
	if users != nil {
		marks, a := inArgs(users)
		q += ` AND user_id IN (` + marks + `)`
		args = append(args, a...)
	}
	rows, err := s.db.QueryContext(ctx, q+` GROUP BY user_id`, args...)
	if err != nil {
		return nil, s.fail("person", err)
	}
	byUser := map[uint64]*personAgg{}
	var ids []uint64
	for rows.Next() {
		p := &personAgg{}
		var v [6]string
		if err := rows.Scan(&p.userID, &p.tickets, &p.accepted, &p.edited, &p.returned, &v[0], &v[1], &v[2], &v[3], &v[4], &v[5]); err != nil {
			rows.Close()
			return nil, s.fail("person.scan", err)
		}
		if err := scanSums(&p.sums, v[:]...); err != nil {
			rows.Close()
			return nil, s.fail("person.sums", err)
		}
		byUser[p.userID] = p
		ids = append(ids, p.userID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, s.fail("person.rows", err)
	}
	res := &dbv1.ListByPersonResponse{Round: r.Proto(c.GetRole(), s.now())}
	if len(ids) == 0 {
		res.Total = sums{}.proto()
		return res, nil
	}
	marks, a := inArgs(ids)
	urows, err := s.db.QueryContext(ctx, `SELECT u.id, u.code, u.name, u.parent_id, IFNULL(p.code, '') FROM users u LEFT JOIN users p ON p.id = u.parent_id
		WHERE u.id IN (`+marks+`)`, a...)
	if err != nil {
		return nil, s.fail("person.users", err)
	}
	type entry struct {
		u         user
		groupCode string
	}
	var list []entry
	for urows.Next() {
		var e entry
		var parent sql.NullInt64
		if err := urows.Scan(&e.u.id, &e.u.code, &e.u.name, &parent, &e.groupCode); err != nil {
			urows.Close()
			return nil, s.fail("person.users", err)
		}
		e.u.parent = uint64(parent.Int64)
		if e.u.parent == 0 {
			e.groupCode = e.u.code
		}
		list = append(list, e)
	}
	urows.Close()
	if err := urows.Err(); err != nil {
		return nil, s.fail("person.users", err)
	}
	// เอเย่นต์ตามด้วยสมาชิกย่อยของตัวเอง เรียงตามรหัส (ระบบเดิม user_code asc)
	sort.Slice(list, func(i, j int) bool {
		if list[i].groupCode != list[j].groupCode {
			return list[i].groupCode < list[j].groupCode
		}
		if (list[i].u.parent == 0) != (list[j].u.parent == 0) {
			return list[i].u.parent == 0
		}
		return list[i].u.code < list[j].u.code
	})
	var total sums
	for _, e := range list {
		p := byUser[e.u.id]
		agent := agentPrice && e.u.parent != 0
		v := p.priced(agent)
		total.add(v)
		res.Rows = append(res.Rows, &dbv1.PersonRow{Member: e.u.ref(), IsSub: e.u.parent != 0, ParentId: e.u.parent, Tickets: p.tickets,
			AcceptedTickets: p.accepted, Edited: p.edited, Returned: p.returned, Amounts: v.proto()})
	}
	res.Total = total.proto()
	return res, nil
}

// ------------------------------------------------------------------ GetTicket

// GetTicket ใบโพย 1 ใบ
func (s *Service) GetTicket(ctx context.Context, req *dbv1.GetTicketRequest) (*dbv1.GetTicketResponse, error) {
	c := req.GetCaller()
	if err := viewer(c); err != nil {
		return nil, err
	}
	var (
		t                  ticketAgg
		roundID            uint64
		rateSet, parentSet sql.NullInt64
		parent             sql.NullInt64
	)
	err := s.db.QueryRowContext(ctx, `SELECT t.id, t.user_id, t.round_id, t.status, t.created_at, t.updated_at, t.rate_set_id, t.parent_rate_set_id,
			u.code, u.name, u.parent_id
		FROM tickets t JOIN users u ON u.id = t.user_id WHERE t.id = ? AND t.owner_id = ?`, req.GetTicketId(), c.GetOwnerId()).
		Scan(&t.id, &t.userID, &roundID, &t.status, &t.created, &t.updated, &rateSet, &parentSet, &t.code, &t.name, &parent)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNotFound
	}
	if err != nil {
		return nil, s.fail("get", err)
	}
	t.parent = uint64(parent.Int64)
	if !canSee(c, &user{id: t.userID, parent: t.parent}) {
		return nil, errNotFound
	}
	r, err := s.round(ctx, c.GetOwnerId(), roundID)
	if err != nil {
		return nil, s.fail("get.round", err)
	}
	agent := isAdmin(c) && t.parent != 0 && parentSet.Valid
	accepted := t.status == "accepted" || t.status == "edited"

	rows, err := s.db.QueryContext(ctx, `SELECT id, bet_type_id, number, amount, amount_effective, discount_amount, parent_discount_amount,
			pay_rate, parent_pay_rate, reduced_mode, reduced_pay_pct, is_reduced, is_win, payout_if_win, parent_payout_if_win, is_changed
		FROM ticket_lines WHERE ticket_id = ? ORDER BY entry_no, id`, t.id)
	if err != nil {
		return nil, s.fail("get.lines", err)
	}
	res := &dbv1.GetTicketResponse{Round: r.Proto(c.GetRole(), s.now())}
	for rows.Next() {
		var (
			l                               dbv1.TicketLine
			amt, eff, disc, pay, payout     string
			pdisc, ppay, mode, pct, ppayout sql.NullString
		)
		if err := rows.Scan(&l.Id, &l.BetType, &l.Number, &amt, &eff, &disc, &pdisc, &pay, &ppay, &mode, &pct, &l.Reduced, &l.IsWin, &payout, &ppayout, &l.Changed); err != nil {
			rows.Close()
			return nil, s.fail("get.scan", err)
		}
		if agent {
			if pdisc.Valid {
				disc = pdisc.String
			}
			if ppay.Valid {
				pay = ppay.String
			}
			if ppayout.Valid {
				payout = ppayout.String
			}
		}
		amtC, _ := money.Parse(amt)
		effC, _ := money.Parse(eff)
		discC, _ := money.Parse(disc)
		payC, _ := money.Parse(pay)
		payoutC, _ := money.Parse(payout)
		l.Cancelled = t.status == "returned" || (l.Changed && effC == 0)
		l.Amount = money.Format(effC)
		if l.Cancelled {
			l.Amount = money.Format(amtC)
		}
		l.Discount = money.Format(discC)
		if mode.String == "percent" && pct.Valid {
			p, _ := money.Parse(pct.String)
			if v, err := money.Percent(payC, p); err == nil {
				payC = v
			}
		}
		l.Pay = money.Format(payC)
		l.IsWin = l.IsWin && accepted && !l.Cancelled
		l.Win = "0.00"
		if l.IsWin {
			l.Win = money.Format(payoutC)
		}
		// ยอดของใบ
		t.bet += amtC
		if accepted {
			t.acc += effC
			t.disc += discC
			if l.IsWin {
				t.win += payoutC
			}
		}
		res.Lines = append(res.Lines, &l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, s.fail("get.rows", err)
	}

	// ใบอื่นของสมาชิกคนนี้ในงวด (ใบที่ = ลำดับตาม id นับทุกสถานะ)
	srows, err := s.db.QueryContext(ctx, `SELECT id FROM tickets WHERE round_id = ? AND user_id = ? ORDER BY id`, roundID, t.userID)
	if err != nil {
		return nil, s.fail("get.siblings", err)
	}
	for srows.Next() {
		var id uint64
		if err := srows.Scan(&id); err != nil {
			srows.Close()
			return nil, s.fail("get.siblings", err)
		}
		no := uint32(len(res.Siblings) + 1)
		if id == t.id {
			t.no = no
		}
		res.Siblings = append(res.Siblings, &dbv1.TicketSibling{Id: id, TicketNo: no})
	}
	srows.Close()
	if err := srows.Err(); err != nil {
		return nil, s.fail("get.siblings", err)
	}
	res.Ticket = t.row(false) // ยอดคิดตามราคาที่เลือกไว้แล้วข้างบน

	set := rateSet
	if agent {
		set = parentSet
	}
	if set.Valid {
		rr, err := s.db.QueryContext(ctx, `SELECT bet_type_id, pay_rate, discount_pct FROM rate_set_items WHERE rate_set_id = ? ORDER BY bet_type_id`, set.Int64)
		if err != nil {
			return nil, s.fail("get.rates", err)
		}
		for rr.Next() {
			var p dbv1.PayoutRate
			var pay, disc string
			if err := rr.Scan(&p.BetType, &pay, &disc); err != nil {
				rr.Close()
				return nil, s.fail("get.rates", err)
			}
			pc, _ := money.Parse(pay)
			dc, _ := money.Parse(disc)
			p.Pay, p.DiscountPct = money.Format(pc), money.Format(dc)
			res.Rates = append(res.Rates, &p)
		}
		rr.Close()
		if err := rr.Err(); err != nil {
			return nil, s.fail("get.rates", err)
		}
	}
	return res, nil
}

// ------------------------------------------------------------------ SumByType

// SumByType สรุปยอดตามประเภทของคนเดียว หรือทั้งสายของเอเย่นต์
func (s *Service) SumByType(ctx context.Context, req *dbv1.SumByTypeRequest) (*dbv1.SumByTypeResponse, error) {
	c := req.GetCaller()
	if err := viewer(c); err != nil {
		return nil, err
	}
	r, err := s.round(ctx, c.GetOwnerId(), req.GetRoundId())
	if err != nil {
		return nil, s.fail("sum.round", err)
	}
	owner := c.GetOwnerId()
	head := req.GetAgentId()
	group := head != 0
	if !group {
		head = req.GetMemberId()
		if head == 0 {
			head = c.GetId()
		}
	}
	h, err := s.loadUser(ctx, owner, head)
	if err != nil {
		return nil, s.fail("sum.member", err)
	}
	users := []uint64{h.id}
	agentPrice := group
	if group {
		if !isAdmin(c) && h.id != c.GetId() {
			return nil, access.ErrDenied
		}
		subs, err := s.children(ctx, owner, h.id)
		if err != nil {
			return nil, s.fail("sum.subs", err)
		}
		users = append(users, subs...)
	} else {
		if !canSee(c, h) {
			return nil, access.ErrDenied
		}
		agentPrice = isAdmin(c)
	}
	marks, a := inArgs(users)
	rows, err := s.db.QueryContext(ctx, `SELECT l.bet_type_id, u.parent_id IS NOT NULL,
			SUM(l.amount_effective), SUM(l.discount_amount), SUM(IF(l.is_win = 1, l.payout_if_win, 0)),
			SUM(IFNULL(l.parent_discount_amount, l.discount_amount)), SUM(IF(l.is_win = 1, IFNULL(l.parent_payout_if_win, l.payout_if_win), 0))
		FROM ticket_lines l JOIN users u ON u.id = l.user_id
		WHERE l.round_id = ? AND l.owner_id = ? AND l.status IN ('accepted','edited') AND l.user_id IN (`+marks+`)
		GROUP BY l.bet_type_id, u.parent_id IS NOT NULL`, append([]any{r.ID, owner}, a...)...)
	if err != nil {
		return nil, s.fail("sum", err)
	}
	byType := make([]sums, 11)
	for rows.Next() {
		var bt uint8
		var isSub bool
		var v [5]string
		if err := rows.Scan(&bt, &isSub, &v[0], &v[1], &v[2], &v[3], &v[4]); err != nil {
			rows.Close()
			return nil, s.fail("sum.scan", err)
		}
		var x sums
		vals := []string{"0", v[0], v[1], v[2], v[3], v[4]}
		if err := scanSums(&x, vals...); err != nil {
			rows.Close()
			return nil, s.fail("sum.parse", err)
		}
		if bt >= 1 && bt <= 10 {
			byType[bt].add(x.priced(agentPrice && isSub))
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, s.fail("sum.rows", err)
	}
	res := &dbv1.SumByTypeResponse{Round: r.Proto(c.GetRole(), s.now()), Member: h.ref(), Group: group}
	var total sums
	for bt := 1; bt <= 10; bt++ {
		res.Rows = append(res.Rows, typeSum(uint32(bt), byType[bt]))
		total.add(byType[bt])
	}
	res.Total = typeSum(0, total)
	return res, nil
}

func typeSum(bt uint32, v sums) *dbv1.TypeSum {
	return &dbv1.TypeSum{BetType: bt, Accepted: money.Format(v.acc), Discount: money.Format(v.disc), Win: money.Format(v.win),
		Summary: money.Format(v.acc - v.disc - v.win)}
}

// ------------------------------------------------------------------ DecideTicket

// DecideTicket รับ / คืนโพยทั้งใบจากหน้าดูโพย (ใช้ bets.Decide ตัวเดียวกับคิวโพย)
func (s *Service) DecideTicket(ctx context.Context, req *dbv1.DecideTicketRequest) (*dbv1.DecideTicketResponse, error) {
	c := req.GetCaller()
	if !isAdmin(c) {
		return nil, access.ErrDenied
	}
	if err := access.Admin(c, Perm); err != nil {
		return nil, err
	}
	var st string
	err := s.db.QueryRowContext(ctx, `SELECT status FROM tickets WHERE id = ? AND owner_id = ?`, req.GetTicketId(), c.GetOwnerId()).Scan(&st)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNotFound
	}
	if err != nil {
		return nil, s.fail("decide", err)
	}
	now := s.now()
	var decided int
	err = store.InTxRetry(ctx, s.db, 3, func(tx *sql.Tx) error {
		var err error
		decided, _, err = bets.Decide(ctx, tx, c, []uint64{req.GetTicketId()}, req.GetAccept(), true, now)
		return err
	})
	if err != nil {
		return nil, s.fail("decide", err)
	}
	if decided == 0 {
		switch {
		case st == "returned":
			return nil, status.Error(codes.FailedPrecondition, "โพยนี้ถูกคืนไปแล้ว")
		case req.GetAccept():
			return nil, status.Error(codes.FailedPrecondition, "โพยนี้รับไปแล้ว")
		default:
			return nil, status.Error(codes.FailedPrecondition, "โพยนี้ไม่อยู่ในงวดปัจจุบัน")
		}
	}
	return &dbv1.DecideTicketResponse{}, nil
}

// ------------------------------------------------------------------ ListAgentDiff

// diffOf ส่วนต่างของเอเย่นต์จากยอดดิบ (นับเฉพาะบรรทัดที่รับแล้ว เหมือนระบบเดิมที่โพยรอยืนยันเป็น 0)
func diffOf(a sums) *dbv1.AgentDiffRow {
	netAgent, netOwner := a.acc-a.disc, a.acc-a.pdisc
	return &dbv1.AgentDiffRow{NetAgent: money.Format(netAgent), NetOwner: money.Format(netOwner), WinAgent: money.Format(a.win),
		WinOwner: money.Format(a.pwin), Diff: money.Format((netAgent - netOwner) + (a.pwin - a.win))}
}

// ListAgentDiff ส่วนต่างรายใบของสมาชิกย่อยของผู้เรียก (เอเย่นต์)
func (s *Service) ListAgentDiff(ctx context.Context, req *dbv1.ListAgentDiffRequest) (*dbv1.ListAgentDiffResponse, error) {
	c := req.GetCaller()
	if c.GetRole() != dbv1.Role_ROLE_MEMBER {
		return nil, access.ErrDenied
	}
	r, err := s.round(ctx, c.GetOwnerId(), req.GetRoundId())
	if err != nil {
		return nil, s.fail("diff.round", err)
	}
	subs, err := s.children(ctx, c.GetOwnerId(), c.GetId())
	if err != nil {
		return nil, s.fail("diff.subs", err)
	}
	list, err := s.loadTickets(ctx, c.GetOwnerId(), r.ID, subs, "")
	if err != nil {
		return nil, s.fail("diff", err)
	}
	res := &dbv1.ListAgentDiffResponse{Round: r.Proto(c.GetRole(), s.now())}
	var total sums
	for i := range list {
		d := diffOf(list[i].sums)
		d.Ticket = list[i].row(false)
		res.Rows = append(res.Rows, d)
		total.add(list[i].sums)
	}
	res.Total = diffOf(total)
	return res, nil
}

// ------------------------------------------------------------------ ListHistoryTickets

// PermHistory สิทธิ์หน้าดูโพยย้อนหลัง (menus.code ของระบบเดิม)
const PermHistory = "ticket_hist"

// ListHistoryTickets โพยของงวดที่ผ่านมา (เลือกใบก่อนแล้วค่อยรวมยอดเฉพาะใบที่เลือก เหมือนระบบเดิม)
func (s *Service) ListHistoryTickets(ctx context.Context, req *dbv1.ListHistoryTicketsRequest) (*dbv1.ListHistoryTicketsResponse, error) {
	c := req.GetCaller()
	if err := access.Admin(c, PermHistory); err != nil {
		return nil, err
	}
	pick := `SELECT t.id FROM tickets t JOIN owners o ON o.id = t.owner_id JOIN users u ON u.id = t.user_id JOIN rounds r ON r.id = t.round_id
		WHERE t.owner_id = ? AND (o.current_round_id IS NULL OR t.round_id <> o.current_round_id)`
	args := []any{c.GetOwnerId()}
	like := func(v string) string {
		return "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(v) + "%"
	}
	if v := strings.TrimSpace(req.GetName()); v != "" {
		pick += ` AND u.name LIKE ?`
		args = append(args, like(v))
	}
	if v := strings.TrimSpace(req.GetCode()); v != "" {
		pick += ` AND u.code LIKE ?`
		args = append(args, like(v))
	}
	if v := strings.TrimLeft(strings.TrimSpace(req.GetTicketNo()), "0"); v != "" {
		if strings.Trim(v, "0123456789") != "" {
			return nil, status.Error(codes.InvalidArgument, "เลขโพยต้องเป็นตัวเลข")
		}
		if len(v) >= 6 {
			pick += ` AND (t.id = ? OR CAST(t.id AS CHAR) LIKE ?)`
			args = append(args, v, "%"+v)
		} else {
			pick += ` AND t.id = ?`
			args = append(args, v)
		}
	}
	for _, d := range []struct{ v, op string }{{req.GetFrom(), ">="}, {req.GetTo(), "<="}} {
		if d.v == "" {
			continue
		}
		if _, err := time.Parse("2006-01-02", d.v); err != nil {
			return nil, status.Error(codes.InvalidArgument, "วันที่ไม่ถูกต้อง")
		}
		pick += ` AND r.period_date ` + d.op + ` ?` // op มาจากค่าคงที่ในโค้ด
		args = append(args, d.v)
	}
	pick += ` AND EXISTS (SELECT 1 FROM ticket_lines l WHERE l.ticket_id = t.id) ORDER BY t.id DESC`
	if n := req.GetLimit(); n > 0 {
		pick += ` LIMIT ?`
		args = append(args, n)
	}
	q := `WITH pick AS (` + pick + `)
		SELECT t.id, t.user_id, u.code, u.name, u.parent_id, t.status, t.created_at, t.updated_at, t.round_id, r.period_date,
			(SELECT COUNT(*) FROM tickets x WHERE x.round_id = t.round_id AND x.user_id = t.user_id AND x.id <= t.id),
			a.s1, a.s2, a.s3, a.s4, a.s5, a.s6
		FROM pick JOIN tickets t ON t.id = pick.id JOIN users u ON u.id = t.user_id JOIN rounds r ON r.id = t.round_id
		JOIN (SELECT ticket_id, ` + lineSums + ` FROM ticket_lines WHERE ticket_id IN (SELECT id FROM pick) GROUP BY ticket_id) a ON a.ticket_id = t.id
		ORDER BY t.id DESC`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, s.fail("history", err)
	}
	defer rows.Close()
	res := &dbv1.ListHistoryTicketsResponse{}
	var total sums
	for rows.Next() {
		var t ticketAgg
		var parent sql.NullInt64
		var roundID uint64
		var period time.Time
		var v [6]string
		if err := rows.Scan(&t.id, &t.userID, &t.code, &t.name, &parent, &t.status, &t.created, &t.updated, &roundID, &period, &t.no,
			&v[0], &v[1], &v[2], &v[3], &v[4], &v[5]); err != nil {
			return nil, s.fail("history.scan", err)
		}
		if err := scanSums(&t.sums, v[:]...); err != nil {
			return nil, s.fail("history.sums", err)
		}
		t.parent = uint64(parent.Int64)
		res.Rows = append(res.Rows, &dbv1.HistoryTicketRow{Ticket: t.row(false), RoundId: roundID, PeriodDate: period.Format("2006-01-02")})
		total.add(t.sums)
	}
	if err := rows.Err(); err != nil {
		return nil, s.fail("history.rows", err)
	}
	res.Total = total.proto()
	return res, nil
}
