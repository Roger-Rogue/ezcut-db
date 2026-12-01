// Package summary หน้าดูเลขทั้งหมดของงวดปัจจุบัน (ระบบเดิม lottery_summary) อ่านอย่างเดียว
//
// ทั้งเว็บอ่านจาก round_number_totals แถวละ (ประเภท, เลข) ซึ่งอัปเดตใน transaction เดียวกับโพย/แทงออกเสมอ:
//
//	แทงเข้า = accepted_amount, แทงออก = sent_amount, รับไว้ = accepted_amount - sent_amount
//
// (สูตรเดียวกับ getLotterySummaryReport -98 ของระบบเดิม ตรวจตอนย้ายข้อมูลใน 03_reconcile แล้ว)
// ดูรายคนอ่านจาก ticket_lines ของคนนั้น (ใช้ index round_id, user_id)
package summary

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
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

// Perm สิทธิ์พนักงานของหน้าดูเลขทั้งหมดและคิวโพย
const Perm = access.PermSummary

// ประเภทที่ไม่ใช่โต๊ด 1..10 (bet_types) โต๊ด = 2, 4
const betTypes = 10

func isTod(bt uint8) bool { return bt == 2 || bt == 4 }

// Normalize เลขโต๊ดเรียงหลัก (ใช้เทียบเลขอั้น/เฝ้าระวัง/ถูกรางวัล) ประเภทอื่นคืนตามเดิม
func Normalize(bt uint8, n string) string {
	if !isTod(bt) {
		return n
	}
	b := []byte(n)
	sort.Slice(b, func(i, j int) bool { return b[i] < b[j] })
	return string(b)
}

var (
	errInternal = status.Error(codes.Internal, "ระบบมีปัญหา!! โปรดกลับมาใช้อีกครั้งภายหลัง")
	errNoMember = status.Error(codes.NotFound, "ไม่พบสมาชิก")
)

// Service บริการหน้าดูเลขทั้งหมด
type Service struct {
	dbv1.UnimplementedSummaryServiceServer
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
	s.log.Error("summary", "op", op, "error", err.Error())
	return errInternal
}

// LoadMember ผู้ใช้ของเว็บนี้ (รวมที่ถูกลบแล้ว เพราะโพยในงวดยังอยู่)
func LoadMember(ctx context.Context, db *sql.DB, ownerID, id uint64) (*dbv1.MemberRef, error) {
	m := &dbv1.MemberRef{}
	err := db.QueryRowContext(ctx, `SELECT id, code, name FROM users WHERE id = ? AND owner_id = ?`, id, ownerID).Scan(&m.Id, &m.Code, &m.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNoMember
	}
	return m, err
}

type key struct {
	bt     uint8
	number string
}

type sum struct {
	amount  money.Cents
	reduced bool
}

// ------------------------------------------------------------------ GetSummaryGrid

// GetSummaryGrid ตารางยอดต่อเลขของงวดปัจจุบัน
func (s *Service) GetSummaryGrid(ctx context.Context, req *dbv1.GetSummaryGridRequest) (*dbv1.GetSummaryGridResponse, error) {
	c := req.GetCaller()
	if err := access.Admin(c, Perm); err != nil {
		return nil, err
	}
	now := s.now()
	r, err := rounds.LoadView(ctx, s.db, c.GetOwnerId(), req.GetRoundId(), now)
	if err != nil {
		return nil, s.fail("grid.round", err)
	}
	res := &dbv1.GetSummaryGridResponse{Round: r.Proto(c.GetRole(), now)}
	if req.GetMemberId() != 0 {
		if res.Member, err = LoadMember(ctx, s.db, c.GetOwnerId(), req.GetMemberId()); err != nil {
			return nil, s.fail("grid.member", err)
		}
	}
	sums, err := s.sums(ctx, r.ID, req.GetView(), req.GetMemberId())
	if err != nil {
		return nil, s.fail("grid.sums", err)
	}
	flags, err := loadFlags(ctx, s.db, r)
	if err != nil {
		return nil, s.fail("grid.flags", err)
	}
	res.Columns, res.Total = columns(sums, flags, req.GetSort())
	if res.Queue, err = queueCounts(ctx, s.db, r.ID); err != nil {
		return nil, s.fail("grid.queue", err)
	}
	return res, nil
}

// columns จัดยอดเป็นคอลัมน์ละประเภท (ครบ 1..10) เรียงตามที่ขอ
func columns(sums map[key]sum, flags *flagSet, order dbv1.SummarySort) ([]*dbv1.SummaryColumn, string) {
	type entry struct {
		number string
		sum
	}
	byType := make([][]entry, betTypes+1)
	for k, v := range sums {
		if k.bt >= 1 && k.bt <= betTypes {
			byType[k.bt] = append(byType[k.bt], entry{k.number, v})
		}
	}
	cols := make([]*dbv1.SummaryColumn, 0, betTypes)
	var total money.Cents
	for bt := uint8(1); bt <= betTypes; bt++ {
		list := byType[bt]
		if order == dbv1.SummarySort_SUMMARY_SORT_NUMBER {
			sort.Slice(list, func(i, j int) bool { return list[i].number < list[j].number })
		} else {
			sort.Slice(list, func(i, j int) bool {
				if list[i].amount != list[j].amount {
					return list[i].amount > list[j].amount
				}
				return list[i].number < list[j].number
			})
		}
		col := &dbv1.SummaryColumn{BetType: uint32(bt), Cells: make([]*dbv1.SummaryCell, len(list))}
		var colTotal money.Cents
		for i, e := range list {
			colTotal += e.amount
			col.Cells[i] = &dbv1.SummaryCell{Number: e.number, Amount: money.Format(e.amount), Flag: flags.of(bt, e.number, e.reduced)}
		}
		col.Total = money.Format(colTotal)
		total += colTotal
		cols = append(cols, col)
	}
	return cols, money.Format(total)
}

const accepted = `('accepted','edited')`

// sums ยอดต่อเลขของมุมมองที่เลือก
func (s *Service) sums(ctx context.Context, roundID uint64, view dbv1.SummaryView, memberID uint64) (map[key]sum, error) {
	if view == dbv1.SummaryView_SUMMARY_VIEW_UNSPECIFIED {
		view = dbv1.SummaryView_SUMMARY_VIEW_KEPT
	}
	out := map[key]sum{}
	add := func(query string, args ...any) error {
		rows, err := s.db.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var k key
			var amt string
			var reduced bool
			if err := rows.Scan(&k.bt, &k.number, &amt, &reduced); err != nil {
				return err
			}
			c, err := money.Parse(amt)
			if err != nil {
				return err
			}
			v := out[k]
			v.amount += c
			v.reduced = v.reduced || reduced
			out[k] = v
		}
		return rows.Err()
	}

	if memberID == 0 {
		var q string
		switch view {
		case dbv1.SummaryView_SUMMARY_VIEW_IN:
			q = `SELECT bet_type_id, number, accepted_amount, reduced_amount > 0 FROM round_number_totals WHERE round_id = ? AND accepted_amount <> 0`
		case dbv1.SummaryView_SUMMARY_VIEW_OUT:
			q = `SELECT bet_type_id, number, sent_amount, 0 FROM round_number_totals WHERE round_id = ? AND sent_amount <> 0`
		default:
			// เลขที่แทงออกหมดแล้วแสดง = 0 เหมือนระบบเดิม
			q = `SELECT bet_type_id, number, accepted_amount - sent_amount, reduced_amount > 0 FROM round_number_totals
				WHERE round_id = ? AND (accepted_amount <> 0 OR sent_amount <> 0)`
		}
		return out, add(q, roundID)
	}

	switch view {
	case dbv1.SummaryView_SUMMARY_VIEW_OUT:
		// ระบบเดิมกรองแทงออกด้วยคนสร้างโพยแทงออก
		return out, add(`SELECT bl.bet_type_id, bl.number, SUM(bl.amount), 0
			FROM betout_lines bl JOIN betouts b ON b.id = bl.betout_id
			WHERE b.round_id = ? AND b.status = 'sent' AND b.created_by_user_id = ?
			GROUP BY bl.bet_type_id, bl.number HAVING SUM(bl.amount) <> 0`, roundID, memberID)
	case dbv1.SummaryView_SUMMARY_VIEW_IN:
		return out, add(`SELECT bet_type_id, number, SUM(amount_effective), MAX(is_reduced)
			FROM ticket_lines WHERE round_id = ? AND user_id = ? AND status IN `+accepted+`
			GROUP BY bet_type_id, number HAVING SUM(amount_effective) <> 0`, roundID, memberID)
	}
	// รับไว้รายคน: แทงเข้าของคนนี้ หักแทงออกที่ส่งแล้วทั้งก้อนจากคนที่แทงบรรทัดใหญ่สุดของเลขนั้น
	// (ยอดเท่ากันเอาบรรทัดที่บันทึกก่อน) เหมือน getLotterySummaryReport -98 รายคนของระบบเดิม
	// (เลขที่แทงออกหมดแล้วเหลือ = 0 ยังแสดง เหมือนมุมมองทั้งเว็บ)
	if err := add(`SELECT bet_type_id, number, SUM(amount_effective), MAX(is_reduced)
		FROM ticket_lines WHERE round_id = ? AND user_id = ? AND status IN `+accepted+`
		GROUP BY bet_type_id, number HAVING SUM(amount_effective) <> 0`, roundID, memberID); err != nil {
		return nil, err
	}
	return out, add(`SELECT n.bet_type_id, n.number, -n.sent_amount, 0 FROM round_number_totals n
		WHERE n.round_id = ? AND n.sent_amount <> 0
		  AND (SELECT l.user_id FROM ticket_lines l
		       WHERE l.round_id = n.round_id AND l.bet_type_id = n.bet_type_id AND l.number = n.number AND l.status IN `+accepted+`
		       ORDER BY l.amount DESC, l.id LIMIT 1) = ?`, roundID, memberID)
}

// ------------------------------------------------------------------ สีของช่อง

type flagSet struct {
	watch map[key]bool
	win   map[key]bool
}

// of สีของช่อง ลำดับเหมือนระบบเดิม: ถูกรางวัล > เฝ้าระวัง > เลขอั้น
func (f *flagSet) of(bt uint8, number string, reduced bool) dbv1.SummaryCellFlag {
	k := key{bt, Normalize(bt, number)}
	switch {
	case f.win[k]:
		return dbv1.SummaryCellFlag_SUMMARY_CELL_FLAG_WIN
	case f.watch[k]:
		return dbv1.SummaryCellFlag_SUMMARY_CELL_FLAG_WATCH
	case reduced:
		return dbv1.SummaryCellFlag_SUMMARY_CELL_FLAG_REDUCED
	}
	return dbv1.SummaryCellFlag_SUMMARY_CELL_FLAG_UNSPECIFIED
}

func loadFlags(ctx context.Context, db *sql.DB, r *rounds.Row) (*flagSet, error) {
	f := &flagSet{watch: map[key]bool{}, win: map[key]bool{}}
	load := func(m map[key]bool, q string) error {
		rows, err := db.QueryContext(ctx, q, r.ID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var k key
			if err := rows.Scan(&k.bt, &k.number); err != nil {
				return err
			}
			m[key{k.bt, Normalize(k.bt, k.number)}] = true
		}
		return rows.Err()
	}
	if err := load(f.watch, `SELECT bet_type_id, number FROM round_number_limits WHERE round_id = ? AND kind = 'watch'`); err != nil {
		return nil, err
	}
	if r.Status == "checked" {
		if err := load(f.win, `SELECT bet_type_id, number FROM round_winning_numbers WHERE round_id = ?`); err != nil {
			return nil, err
		}
	}
	return f, nil
}

// ------------------------------------------------------------------ คิว

func queueCounts(ctx context.Context, db *sql.DB, roundID uint64) ([]*dbv1.QueueCount, error) {
	rows, err := db.QueryContext(ctx, `SELECT u.id, u.code, u.name, q.n
		FROM (SELECT user_id, COUNT(*) AS n FROM tickets WHERE round_id = ? AND status = 'pending' GROUP BY user_id) q
		JOIN users u ON u.id = q.user_id ORDER BY u.code, u.id`, roundID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*dbv1.QueueCount
	for rows.Next() {
		q := &dbv1.QueueCount{Member: &dbv1.MemberRef{}}
		if err := rows.Scan(&q.Member.Id, &q.Member.Code, &q.Member.Name, &q.Count); err != nil {
			return nil, err
		}
		out = append(out, q)
	}
	return out, rows.Err()
}

// ------------------------------------------------------------------ GetNumberDetail

// GetNumberDetail คนที่แทงเลขนี้ และโพยแทงออกที่ส่งเลขนี้
func (s *Service) GetNumberDetail(ctx context.Context, req *dbv1.GetNumberDetailRequest) (*dbv1.GetNumberDetailResponse, error) {
	c := req.GetCaller()
	if err := access.Admin(c, Perm); err != nil {
		return nil, err
	}
	bt, number := req.GetBetType(), req.GetNumber()
	if bt < 1 || bt > betTypes || !validNumber(number) {
		return nil, status.Error(codes.InvalidArgument, "เลขไม่ถูกต้อง")
	}
	r, err := rounds.LoadView(ctx, s.db, c.GetOwnerId(), req.GetRoundId(), s.now())
	if err != nil {
		return nil, s.fail("detail.round", err)
	}
	view := req.GetView()
	if view == dbv1.SummaryView_SUMMARY_VIEW_UNSPECIFIED {
		view = dbv1.SummaryView_SUMMARY_VIEW_KEPT
	}
	res := &dbv1.GetNumberDetailResponse{}
	if view != dbv1.SummaryView_SUMMARY_VIEW_OUT {
		if res.Rows, err = s.memberRows(ctx, r.ID, uint8(bt), number, req.GetMemberId()); err != nil {
			return nil, s.fail("detail.members", err)
		}
	}
	if view != dbv1.SummaryView_SUMMARY_VIEW_IN {
		rows, err := s.betoutRows(ctx, r.ID, uint8(bt), number, req.GetMemberId())
		if err != nil {
			return nil, s.fail("detail.betouts", err)
		}
		res.Rows = append(res.Rows, rows...)
	}
	return res, nil
}

func validNumber(n string) bool {
	if len(n) < 1 || len(n) > 3 {
		return false
	}
	for i := 0; i < len(n); i++ {
		if n[i] < '0' || n[i] > '9' {
			return false
		}
	}
	return true
}

func (s *Service) memberRows(ctx context.Context, roundID uint64, bt uint8, number string, memberID uint64) ([]*dbv1.NumberDetailRow, error) {
	q := `SELECT l.user_id, u.code, u.name, SUM(l.amount_effective) AS amt, COUNT(DISTINCT l.ticket_id), MAX(l.is_reduced)
		FROM ticket_lines l JOIN users u ON u.id = l.user_id
		WHERE l.round_id = ? AND l.bet_type_id = ? AND l.number = ? AND l.status IN ` + accepted
	args := []any{roundID, bt, number}
	if memberID != 0 {
		q += ` AND l.user_id = ?`
		args = append(args, memberID)
	}
	q += ` GROUP BY l.user_id, u.code, u.name HAVING amt <> 0 ORDER BY amt DESC, u.code`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*dbv1.NumberDetailRow
	for rows.Next() {
		var code, name, amt string
		row := &dbv1.NumberDetailRow{}
		if err := rows.Scan(&row.MemberId, &code, &name, &amt, &row.Tickets, &row.Reduced); err != nil {
			return nil, err
		}
		c, err := money.Parse(amt)
		if err != nil {
			return nil, err
		}
		row.Label, row.Amount = code+" - "+name, money.Format(c)
		out = append(out, row)
	}
	return out, rows.Err()
}

// betoutRows โพยแทงออกที่ส่งเลขนี้แล้ว ยอดติดลบ ชื่อแถวแบบระบบเดิม "1.ปลายทาง : ใบที่ n"
func (s *Service) betoutRows(ctx context.Context, roundID uint64, bt uint8, number string, memberID uint64) ([]*dbv1.NumberDetailRow, error) {
	q := `SELECT b.id, b.send_method, d.kind, d.name, tow.name, tu.code,
			(SELECT COUNT(*) FROM betouts x WHERE x.round_id = b.round_id AND x.id <= b.id) AS no,
			SUM(bl.amount) AS amt
		FROM betout_lines bl JOIN betouts b ON b.id = bl.betout_id
		LEFT JOIN dealers d ON d.id = b.dealer_id
		LEFT JOIN owners tow ON tow.id = d.target_owner_id
		LEFT JOIN users tu ON tu.id = d.target_user_id
		WHERE b.round_id = ? AND b.status = 'sent' AND bl.bet_type_id = ? AND bl.number = ?`
	args := []any{roundID, bt, number}
	if memberID != 0 {
		// ระบบเดิมกรองด้วยคนสร้างโพยแทงออก
		q += ` AND b.created_by_user_id = ?`
		args = append(args, memberID)
	}
	q += ` GROUP BY b.id, b.send_method, d.kind, d.name, tow.name, tu.code HAVING amt <> 0 ORDER BY amt DESC, b.id`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*dbv1.NumberDetailRow
	for rows.Next() {
		var (
			id                               uint64
			method, kind, dealer, tOwn, tUsr sql.NullString
			no                               uint32
			amt                              string
		)
		if err := rows.Scan(&id, &method, &kind, &dealer, &tOwn, &tUsr, &no, &amt); err != nil {
			return nil, err
		}
		c, err := money.Parse(amt)
		if err != nil {
			return nil, err
		}
		label := betoutLabel(method.String, kind.String, dealer.String, tOwn.String, tUsr.String)
		out = append(out, &dbv1.NumberDetailRow{
			Label:   fmt.Sprintf("%d.%s : ใบที่ %d", len(out)+1, label, no),
			Tickets: 1, Amount: money.Format(-c), Betout: true,
		})
	}
	return out, rows.Err()
}

// betoutLabel ปลายทางของโพยแทงออก (ระบบเดิม getLotterySummaryDetail)
func betoutLabel(method, kind, dealer, targetOwner, targetUser string) string {
	dest := dealer
	if kind == "in_system" {
		dest = strings.TrimSpace(targetOwner + " : " + targetUser)
	}
	switch method {
	case "print":
		return "พิมพ์ส่ง : " + dest
	case "file":
		return "บันทึกไฟล์ : " + dest
	case "web":
		if targetOwner != "" {
			return targetOwner
		}
		return dealer
	}
	return "ยังไม่ได้ส่ง"
}
