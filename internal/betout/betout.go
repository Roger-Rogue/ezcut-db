// Package betout แทงออก (ezcut.db.v1.BetoutService): บันทึก ส่ง (พิมพ์/ไฟล์) ยกเลิก และสรุปตามเจ้ามือ
//
// กติกาตามระบบเดิม (AdminController::betout / betout_view / betout_ticket_view / betout_sum*, ApiController::saveTicketBetOut /
// saveBetoutTicketStatus / cancelBetoutTicket อ่านล่าสุด 1 ธ.ค. 2569 commit 435db7f, ส่งผ่านเว็บ commit 0dbca0c สรุปใน docs/legacy_notes.md)
// ต่างจากเดิม: ตรวจเลข/ยอดฝั่ง server, ตรึงราคาเจ้ามือตอนส่ง, ยอดรับไว้ (sent_amount) ปรับใน transaction เดียวกับการส่ง/ยกเลิก,
// ตรวจสิทธิ์และจำกัดเว็บทุกคำสั่ง (เดิม API ไม่เช็ก) ส่งผ่านเว็บอยู่ที่ transfer.go ตัดเลข / สู้บน-ล่าง อยู่ที่แพ็กเกจ summary
package betout

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	dbv1 "github.com/Roger-Rogue/ezcut-db/gen/ezcut/db/v1"
	"github.com/Roger-Rogue/ezcut-db/internal/access"
	"github.com/Roger-Rogue/ezcut-db/internal/bets"
	"github.com/Roger-Rogue/ezcut-db/internal/ids"
	"github.com/Roger-Rogue/ezcut-db/internal/money"
	"github.com/Roger-Rogue/ezcut-db/internal/rounds"
	"github.com/Roger-Rogue/ezcut-db/internal/store"
)

const (
	// PermSave หน้าแทงออก, PermView ยอดแทงออก/สรุป (menus.code ของระบบเดิม)
	PermSave = "betout"
	PermView = "betout_view"
	// MaxLines บรรทัดต่อใบ, MaxAmount ยอดต่อบรรทัด (บาท)
	MaxLines  = 500
	MaxAmount = 1_000_000_000
)

// หน้าที่บันทึกโพยแทงออกได้ (ตัดเลข / สู้บน / สู้ล่าง บันทึกผลเป็นโพยแทงออก)
var savePages = []string{PermSave, "betout_cut", "fight_top", "fight_bot"}

// canSave มีสิทธิ์หน้าที่บันทึกโพยแทงออกได้ (page ว่าง = หน้าใดก็ได้)
func canSave(c *dbv1.Caller, page string) bool {
	for _, p := range savePages {
		if (page == "" || page == p) && access.Admin(c, p) == nil {
			return true
		}
	}
	return false
}

var digits = [...]int{0, 3, 3, 2, 2, 1, 3, 2, 1, 3, 3}

var (
	errInternal = status.Error(codes.Internal, "ระบบมีปัญหา!! โปรดกลับมาใช้อีกครั้งภายหลัง")
	errNotFound = status.Error(codes.NotFound, "ไม่พบโพยแทงออกนี้")
	errDealer   = status.Error(codes.NotFound, "ไม่พบเจ้ามือแทงออกนี้")
)

func roundClosed(msg string) error {
	st, err := status.New(codes.FailedPrecondition, msg).WithDetails(&errdetails.ErrorInfo{Reason: "ROUND_CLOSED", Domain: "ezcut-db"})
	if err != nil {
		return status.Error(codes.FailedPrecondition, msg)
	}
	return st.Err()
}

// Service บริการแทงออก
type Service struct {
	dbv1.UnimplementedBetoutServiceServer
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
	s.log.Error("betout", "op", op, "error", err.Error())
	return errInternal
}

func iso(t time.Time) string { return t.In(store.Bangkok).Format(time.RFC3339) }

// ------------------------------------------------------------------ บันทึกได้ไหม

// form สถานะหน้าแทงออก (ระบบเดิม: ตรวจผลแล้ว/ยกเลิก ห้ามทุกคน, พนักงานต้องเปิดรับพนักงานอยู่และยังไม่เลยเวลาปิดรับอัตโนมัติ)
func (s *Service) form(ctx context.Context, c *dbv1.Caller) (*rounds.Row, *dbv1.GetBetoutFormResponse, error) {
	now := s.now()
	r, err := rounds.LoadCurrent(ctx, s.db, c.GetOwnerId(), now)
	if err != nil {
		return nil, nil, err
	}
	res := &dbv1.GetBetoutFormResponse{NextNo: 1}
	if r == nil || r.Status == "cancelled" {
		res.Reason = "ไม่มีหวยเปิดอยู่ กรุณาเปิดหวยก่อน"
		return nil, res, nil
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) + 1 FROM betouts WHERE round_id = ?`, r.ID).Scan(&res.NextNo); err != nil {
		return nil, nil, err
	}
	switch {
	case r.Status != "open" && r.Status != "closed":
		res.Reason = "หวยงวดนี้ออกผลแล้ว ไม่สามารถแทงออกได้"
	case c.GetRole() != dbv1.Role_ROLE_OWNER && !r.StaffCanBet:
		res.Reason = "ไม่สามารถแทงออกได้ เนื่องจากหวยปิดรับแล้ว"
	case c.GetRole() != dbv1.Role_ROLE_OWNER && r.Status == "open" && r.AutoClose && !now.Before(r.CloseAt):
		res.Reason = "ไม่สามารถแทงออกได้ เนื่องจากเลยเวลาปิดรับแล้ว"
	default:
		res.CanSave = true
	}
	return r, res, nil
}

// GetBetoutForm หน้าแทงออก
func (s *Service) GetBetoutForm(ctx context.Context, req *dbv1.GetBetoutFormRequest) (*dbv1.GetBetoutFormResponse, error) {
	c := req.GetCaller()
	if !canSave(c, "") {
		return nil, access.ErrDenied
	}
	_, res, err := s.form(ctx, c)
	if err != nil {
		return nil, s.fail("form", err)
	}
	return res, nil
}

// requireSave ตรวจว่าบันทึก/ส่ง/ยกเลิกได้ตอนนี้ คืนงวดปัจจุบัน
func (s *Service) requireSave(ctx context.Context, c *dbv1.Caller) (*rounds.Row, error) {
	r, f, err := s.form(ctx, c)
	if err != nil {
		return nil, err
	}
	if !f.GetCanSave() {
		return nil, roundClosed(f.GetReason())
	}
	return r, nil
}

// lockRound ล็อกงวดปัจจุบันแบบแชร์ใน transaction และตรวจว่ายังเป็นงวดเดิมที่เปิดรับ/ปิดรับ
func lockRound(ctx context.Context, tx *sql.Tx, ownerID, roundID uint64) error {
	var id uint64
	var st string
	err := tx.QueryRowContext(ctx, `SELECT r.id, r.status FROM owners o JOIN rounds r ON r.id = o.current_round_id WHERE o.id = ? FOR SHARE`, ownerID).Scan(&id, &st)
	if errors.Is(err, sql.ErrNoRows) {
		return roundClosed("ไม่มีหวยเปิดอยู่ กรุณาเปิดหวยก่อน")
	}
	if err != nil {
		return err
	}
	if id != roundID || (st != "open" && st != "closed") {
		return roundClosed("งวดเปลี่ยนแล้ว กรุณาโหลดหน้าใหม่")
	}
	return nil
}

// ------------------------------------------------------------------ SaveBetout

// SaveBetout บันทึกโพยแทงออก
func (s *Service) SaveBetout(ctx context.Context, req *dbv1.SaveBetoutRequest) (*dbv1.SaveBetoutResponse, error) {
	c := req.GetCaller()
	if !canSave(c, req.GetPage()) {
		return nil, access.ErrDenied
	}
	in := req.GetLines()
	if len(in) == 0 {
		return nil, status.Error(codes.InvalidArgument, "กรุณากรอกข้อมูลให้ถูกต้อง")
	}
	if len(in) > MaxLines {
		return nil, status.Error(codes.InvalidArgument, fmt.Sprintf("บันทึกได้ไม่เกิน %d รายการต่อใบ", MaxLines))
	}
	type line struct {
		bt     uint8
		number string
		amount int64
	}
	lines := make([]line, len(in))
	for i, l := range in {
		bt, n := l.GetBetType(), strings.TrimSpace(l.GetNumber())
		if bt < 1 || bt > 10 || len(n) != digits[bt] || strings.Trim(n, "0123456789") != "" || l.GetAmount() <= 0 || l.GetAmount() > MaxAmount {
			return nil, status.Error(codes.InvalidArgument, fmt.Sprintf("รายการที่ %d ไม่ถูกต้อง", i+1))
		}
		lines[i] = line{uint8(bt), bets.Normalize(uint8(bt), n), l.GetAmount()}
	}
	r, err := s.requireSave(ctx, c)
	if err != nil {
		return nil, s.fail("save.form", err)
	}
	now := s.now()
	id := s.ids.Next()
	res := &dbv1.SaveBetoutResponse{Id: id}
	err = store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		if err := lockRound(ctx, tx, c.GetOwnerId(), r.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO betouts (id, round_id, owner_id, created_by_user_id, status, created_at) VALUES (?, ?, ?, ?, 'draft', ?)`,
			id, r.ID, c.GetOwnerId(), c.GetId(), now); err != nil {
			return err
		}
		args := make([]any, 0, len(lines)*6)
		for _, l := range lines {
			args = append(args, s.ids.Next(), id, r.ID, l.bt, l.number, money.Format(l.amount*100))
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO betout_lines (id, betout_id, round_id, bet_type_id, number, amount) VALUES `+
			strings.Repeat(",(?,?,?,?,?,?)", len(lines))[1:], args...); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM betouts WHERE round_id = ? AND id <= ?`, r.ID, id).Scan(&res.No)
	})
	if err != nil {
		return nil, s.fail("save", err)
	}
	return res, nil
}

// ------------------------------------------------------------------ รายการ / ใบ

var statusOf = map[string]dbv1.BetoutStatus{
	"draft": dbv1.BetoutStatus_BETOUT_STATUS_DRAFT, "sent": dbv1.BetoutStatus_BETOUT_STATUS_SENT, "cancelled": dbv1.BetoutStatus_BETOUT_STATUS_CANCELLED,
}

var methodOf = map[string]dbv1.SendMethod{
	"print": dbv1.SendMethod_SEND_METHOD_PRINT, "file": dbv1.SendMethod_SEND_METHOD_FILE, "web": dbv1.SendMethod_SEND_METHOD_WEB,
}

// ชื่อเจ้ามือ: ในระบบใช้ชื่อเว็บปลายทาง (เหมือน v_betout_dealer)
const dealerName = `COALESCE(tow.name, d.name)`

type betoutRow struct {
	row    *dbv1.BetoutRow
	status string
	method string
}

func (s *Service) rows(ctx context.Context, ownerID, roundID uint64, onlyID uint64) ([]betoutRow, error) {
	q := `SELECT b.id, ROW_NUMBER() OVER (ORDER BY b.id), COALESCE(t.total, 0), b.status, b.dealer_id, ` + dealerName + `, d.kind,
			IFNULL(b.send_method, ''), b.sent_at, b.created_at, IFNULL(b.remark, '')
		FROM betouts b LEFT JOIN dealers d ON d.id = b.dealer_id LEFT JOIN owners tow ON tow.id = d.target_owner_id
		LEFT JOIN (SELECT betout_id, SUM(amount) AS total FROM betout_lines WHERE round_id = ? GROUP BY betout_id) t ON t.betout_id = b.id
		WHERE b.round_id = ? AND b.owner_id = ?`
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY b.id`, roundID, roundID, ownerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []betoutRow
	for rows.Next() {
		var (
			r           = &dbv1.BetoutRow{}
			total, st   string
			dealerID    sql.NullInt64
			dname, kind sql.NullString
			method      string
			sent        sql.NullTime
			created     time.Time
		)
		if err := rows.Scan(&r.Id, &r.No, &total, &st, &dealerID, &dname, &kind, &method, &sent, &created, &r.Remark); err != nil {
			return nil, err
		}
		if onlyID != 0 && r.Id != onlyID {
			continue
		}
		tc, err := money.Parse(total)
		if err != nil {
			return nil, err
		}
		r.Total, r.Status, r.SendMethod, r.CreatedAt = money.Format(tc), statusOf[st], methodOf[method], iso(created)
		if dealerID.Valid {
			r.Dealer = &dbv1.Dealer{Id: uint64(dealerID.Int64), Name: dname.String, InSystem: kind.String == "in_system"}
		}
		if sent.Valid {
			r.SentAt = iso(sent.Time)
		}
		out = append(out, betoutRow{row: r, status: st, method: method})
	}
	return out, rows.Err()
}

// ListBetouts โพยแทงออกของงวดปัจจุบัน
func (s *Service) ListBetouts(ctx context.Context, req *dbv1.ListBetoutsRequest) (*dbv1.ListBetoutsResponse, error) {
	c := req.GetCaller()
	if err := access.Admin(c, PermView); err != nil {
		return nil, err
	}
	r, err := rounds.LoadView(ctx, s.db, c.GetOwnerId(), req.GetRoundId(), s.now())
	if err != nil {
		return nil, s.fail("list.round", err)
	}
	list, err := s.rows(ctx, c.GetOwnerId(), r.ID, 0)
	if err != nil {
		return nil, s.fail("list", err)
	}
	no := strings.TrimLeft(strings.TrimSpace(req.GetNo()), "0")
	res := &dbv1.ListBetoutsResponse{}
	for i := len(list) - 1; i >= 0; i-- {
		b := list[i].row
		switch {
		case strings.TrimSpace(req.GetNo()) != "" && fmt.Sprint(b.GetNo()) != no:
			continue
		case req.GetUnsent() && b.GetDealer() != nil:
			continue
		case req.GetDealerId() != 0 && b.GetDealer().GetId() != req.GetDealerId():
			continue
		}
		res.Rows = append(res.Rows, b)
	}
	return res, nil
}

func (s *Service) dealers(ctx context.Context, ownerID uint64) ([]*dbv1.Dealer, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT d.id, `+dealerName+` AS dname, d.kind FROM dealers d LEFT JOIN owners tow ON tow.id = d.target_owner_id
		WHERE d.owner_id = ? AND d.deleted_at IS NULL ORDER BY dname, d.id`, ownerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*dbv1.Dealer
	for rows.Next() {
		d := &dbv1.Dealer{}
		var kind string
		if err := rows.Scan(&d.Id, &d.Name, &kind); err != nil {
			return nil, err
		}
		d.InSystem = kind == "in_system"
		out = append(out, d)
	}
	return out, rows.Err()
}

// ListDealers เจ้ามือแทงออกของเว็บ
func (s *Service) ListDealers(ctx context.Context, req *dbv1.ListDealersRequest) (*dbv1.ListDealersResponse, error) {
	c := req.GetCaller()
	if err := access.Admin(c, PermView); err != nil {
		return nil, err
	}
	list, err := s.dealers(ctx, c.GetOwnerId())
	if err != nil {
		return nil, s.fail("dealers", err)
	}
	return &dbv1.ListDealersResponse{Dealers: list}, nil
}

// GetBetout ใบแทงออก
func (s *Service) GetBetout(ctx context.Context, req *dbv1.GetBetoutRequest) (*dbv1.GetBetoutResponse, error) {
	c := req.GetCaller()
	if err := access.Admin(c, PermView); err != nil {
		return nil, err
	}
	r, f, err := s.form(ctx, c)
	if err != nil {
		return nil, s.fail("get.form", err)
	}
	// ดูย้อนหลัง: ใบของงวดอื่น อ่านอย่างเดียว (ส่ง/ยกเลิกไม่ได้)
	if req.GetRoundId() != 0 && (r == nil || r.ID != req.GetRoundId()) {
		if r, err = rounds.LoadView(ctx, s.db, c.GetOwnerId(), req.GetRoundId(), s.now()); err != nil {
			return nil, s.fail("get.view", err)
		}
		f = &dbv1.GetBetoutFormResponse{}
	}
	if r == nil {
		return nil, rounds.ErrNoRound
	}
	list, err := s.rows(ctx, c.GetOwnerId(), r.ID, req.GetId())
	if err != nil {
		return nil, s.fail("get", err)
	}
	if len(list) == 0 {
		return nil, errNotFound
	}
	b := list[0]
	res := &dbv1.GetBetoutResponse{Row: b.row, PeriodDate: r.PeriodDate.Format("2006-01-02")}
	if err := s.db.QueryRowContext(ctx, `SELECT name FROM owners WHERE id = ?`, c.GetOwnerId()).Scan(&res.OwnerName); err != nil {
		return nil, s.fail("get.owner", err)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT bet_type_id, number, IF(? = 'cancelled', IFNULL(original_amount, amount), amount) FROM betout_lines
		WHERE betout_id = ? ORDER BY id`, b.status, b.row.GetId())
	if err != nil {
		return nil, s.fail("get.lines", err)
	}
	for rows.Next() {
		l := &dbv1.BetoutLine{}
		var amt string
		if err := rows.Scan(&l.BetType, &l.Number, &amt); err != nil {
			rows.Close()
			return nil, s.fail("get.lines", err)
		}
		ac, _ := money.Parse(amt)
		l.Amount = money.Format(ac)
		res.Lines = append(res.Lines, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, s.fail("get.lines", err)
	}
	if res.Dealers, err = s.dealers(ctx, c.GetOwnerId()); err != nil {
		return nil, s.fail("get.dealers", err)
	}
	locked, note, err := s.transferState(ctx, b.row.GetId(), s.now())
	if err != nil {
		return nil, s.fail("get.transfer", err)
	}
	res.TransferNote = note
	editable := f.GetCanSave() && b.status != "cancelled" && !(b.method == "web" && locked)
	res.CanSend, res.CanCancel = editable, editable
	return res, nil
}

// ------------------------------------------------------------------ ส่ง / ยกเลิก

type lineVal struct {
	id     uint64
	key    bets.Key
	amount money.Cents
}

// lockBetout ล็อกใบแทงออก + อ่านบรรทัด (ภายใน transaction ที่ล็อกงวดแล้ว)
func lockBetout(ctx context.Context, tx *sql.Tx, ownerID, roundID, id uint64) (string, string, []lineVal, error) {
	var st, method string
	err := tx.QueryRowContext(ctx, `SELECT status, IFNULL(send_method, '') FROM betouts WHERE id = ? AND owner_id = ? AND round_id = ? FOR UPDATE`,
		id, ownerID, roundID).Scan(&st, &method)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil, errNotFound
	}
	if err != nil {
		return "", "", nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, bet_type_id, number, amount FROM betout_lines WHERE betout_id = ? ORDER BY id FOR UPDATE`, id)
	if err != nil {
		return "", "", nil, err
	}
	defer rows.Close()
	var out []lineVal
	for rows.Next() {
		var l lineVal
		var amt string
		if err := rows.Scan(&l.id, &l.key.BetType, &l.key.Number, &amt); err != nil {
			return "", "", nil, err
		}
		if l.amount, err = money.Parse(amt); err != nil {
			return "", "", nil, err
		}
		out = append(out, l)
	}
	return st, method, out, rows.Err()
}

// betoutKeys เลขของใบ (เรียงสำหรับล็อก) — อ่านนอก transaction เพื่อสร้างแถวยอดรวมก่อน
func (s *Service) betoutKeys(ctx context.Context, id uint64) ([]bets.Key, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT bet_type_id, number FROM betout_lines WHERE betout_id = ?`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []bets.Key
	for rows.Next() {
		var k bets.Key
		if err := rows.Scan(&k.BetType, &k.Number); err != nil {
			return nil, err
		}
		keys = append(keys, k)
	}
	return bets.SortKeys(keys), rows.Err()
}

// addSent ปรับยอดแทงออกที่ส่งแล้วของเลข (sign +1 ส่ง, -1 ยกเลิกใบที่ส่งแล้ว) ล็อกแถวตามลำดับคีย์ก่อน
func addSent(ctx context.Context, tx *sql.Tx, roundID uint64, lines []lineVal, sign money.Cents) error {
	by := map[bets.Key]money.Cents{}
	var keys []bets.Key
	for _, l := range lines {
		if _, ok := by[l.key]; !ok {
			keys = append(keys, l.key)
		}
		by[l.key] += l.amount
	}
	keys = bets.SortKeys(keys)
	if err := bets.LockTotals(ctx, tx, roundID, keys); err != nil {
		return err
	}
	for _, k := range keys {
		if _, err := tx.ExecContext(ctx, `UPDATE round_number_totals SET sent_amount = sent_amount + ? WHERE round_id = ? AND bet_type_id = ? AND number = ?`,
			money.Format(sign*by[k]), roundID, k.BetType, k.Number); err != nil {
			return err
		}
	}
	return nil
}

// SendBetout ส่งให้เจ้ามือ (พิมพ์ส่ง / บันทึกไฟล์ / ส่งผ่านเว็บ)
func (s *Service) SendBetout(ctx context.Context, req *dbv1.SendBetoutRequest) (*dbv1.SendBetoutResponse, error) {
	c := req.GetCaller()
	if err := access.Admin(c, PermView); err != nil {
		return nil, err
	}
	method, ok := map[dbv1.SendMethod]string{
		dbv1.SendMethod_SEND_METHOD_PRINT: "print", dbv1.SendMethod_SEND_METHOD_FILE: "file", dbv1.SendMethod_SEND_METHOD_WEB: "web",
	}[req.GetMethod()]
	if !ok {
		return nil, status.Error(codes.InvalidArgument, "วิธีส่งไม่ถูกต้อง")
	}
	expected := money.Cents(-1)
	if v := strings.TrimSpace(req.GetExpectedAccepted()); v != "" && method == "web" {
		e, err := money.Parse(v)
		if err != nil || e < 0 {
			return nil, status.Error(codes.InvalidArgument, "ยอดที่คำนวณไว้ไม่ถูกต้อง")
		}
		expected = e
	}
	r, err := s.requireSave(ctx, c)
	if err != nil {
		return nil, s.fail("send.form", err)
	}
	d, err := s.loadDealer(ctx, c.GetOwnerId(), req.GetDealerId())
	if err != nil {
		return nil, s.fail("send.dealer", err)
	}
	rates, err := s.dealerRates(ctx, d.rateSet)
	if err != nil {
		return nil, s.fail("send.rates", err)
	}
	keys, err := s.betoutKeys(ctx, req.GetId())
	if err != nil {
		return nil, s.fail("send.keys", err)
	}
	if err := bets.EnsureTotals(ctx, s.db, r.ID, keys); err != nil {
		return nil, s.fail("send.totals", err)
	}
	now := s.now()
	var web *webPlan
	if method == "web" {
		if web, err = s.planWeb(ctx, c.GetOwnerId(), r, d, now); err != nil {
			return nil, s.fail("send.target", err)
		}
		if err := bets.EnsureTotals(ctx, s.db, web.round.ID, keys); err != nil {
			return nil, s.fail("send.target.totals", err)
		}
	}
	err = store.InTxRetry(ctx, s.db, 3, func(tx *sql.Tx) error {
		if err := lockRound(ctx, tx, c.GetOwnerId(), r.ID); err != nil {
			return err
		}
		st, oldMethod, lines, err := lockBetout(ctx, tx, c.GetOwnerId(), r.ID, req.GetId())
		if err != nil {
			return err
		}
		var total money.Cents
		for _, l := range lines {
			total += l.amount
		}
		switch {
		case st == "cancelled":
			return status.Error(codes.FailedPrecondition, "โพยใบนี้ยกเลิกไปแล้ว")
		case total <= 0:
			return errNoLines
		}
		// ใบที่ส่งผ่านเว็บอยู่: โพยฝั่งรับเดิมยอดเป็น 0 ก่อน (ส่งเข้าเว็บเดิมจะได้ไม่นับยอดซ้ำ)
		if oldMethod == "web" {
			if err := s.revertTransfer(ctx, tx, req.GetId(), now); err != nil {
				return err
			}
		}
		amounts, pcts := map[uint64]money.Cents{}, map[uint64]money.Cents{}
		if web != nil {
			if amounts, pcts, err = s.transferTx(ctx, tx, c, r, web, req.GetId(), lines, expected, now); err != nil {
				return err
			}
		}
		// ยอดส่งออกของเลข: ใบที่ส่งแล้วหักยอดเดิมก่อน แล้วบวกยอดใหม่ (รายการที่ปลายทางไม่รับ = 0)
		var delta []lineVal
		for _, l := range lines {
			amt := l.amount
			if a, ok := amounts[l.id]; ok {
				amt = a
			}
			if st == "sent" {
				amt -= l.amount
			}
			if amt != 0 {
				delta = append(delta, lineVal{id: l.id, key: l.key, amount: amt})
			}
		}
		if err := addSent(ctx, tx, r.ID, delta, 1); err != nil {
			return err
		}
		// ตรึงราคาเจ้ามือลงบรรทัด (ส่งซ้ำ = ตรึงใหม่ตามเจ้ามือที่เลือก)
		for _, l := range lines {
			if a, ok := amounts[l.id]; ok && a != l.amount {
				// ปลายทางไม่รับ: ยอดเป็น 0 เก็บยอดเดิมไว้ (ระบบเดิม updateBetoutList)
				if _, err := tx.ExecContext(ctx, `UPDATE betout_lines SET original_amount = amount, amount = 0, pay_rate = NULL, discount_pct = NULL,
					discount_amount = NULL, payout_if_win = NULL, payout_pct = 100, is_changed = 1 WHERE id = ?`, l.id); err != nil {
					return err
				}
				continue
			}
			pct := money.Cents(10000)
			if p, ok := pcts[l.id]; ok {
				pct = p
			}
			var pay, disc, discAmt, payout any
			if rt, ok := rates[l.key.BetType]; ok {
				d, err := money.Percent(l.amount, rt[1])
				if err != nil {
					return err
				}
				p, err := money.MulDivRound(l.amount, rt[0], 100)
				if err != nil {
					return err
				}
				if p, err = money.MulDivRound(p, pct, 10000); err != nil {
					return err
				}
				pay, disc, discAmt, payout = money.Format(rt[0]), money.Format(rt[1]), money.Format(d), money.Format(p)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE betout_lines SET pay_rate = ?, discount_pct = ?, discount_amount = ?, payout_if_win = ?, payout_pct = ?
				WHERE id = ?`, pay, disc, discAmt, payout, money.Format(pct), l.id); err != nil {
				return err
			}
		}
		var set any
		if d.rateSet.Valid {
			set = d.rateSet.Int64
		}
		_, err = tx.ExecContext(ctx, `UPDATE betouts SET status = 'sent', dealer_id = ?, send_method = ?, dealer_rate_set_id = ?, sent_at = ?, sent_by_user_id = ?
			WHERE id = ?`, req.GetDealerId(), method, set, now, c.GetId(), req.GetId())
		return err
	})
	if err != nil {
		return nil, s.fail("send", err)
	}
	return &dbv1.SendBetoutResponse{}, nil
}

// CancelBetout ยกเลิกโพยแทงออก
func (s *Service) CancelBetout(ctx context.Context, req *dbv1.CancelBetoutRequest) (*dbv1.CancelBetoutResponse, error) {
	c := req.GetCaller()
	if err := access.Admin(c, PermView); err != nil {
		return nil, err
	}
	r, err := s.requireSave(ctx, c)
	if err != nil {
		return nil, s.fail("cancel.form", err)
	}
	now := s.now()
	err = store.InTxRetry(ctx, s.db, 3, func(tx *sql.Tx) error {
		if err := lockRound(ctx, tx, c.GetOwnerId(), r.ID); err != nil {
			return err
		}
		st, method, lines, err := lockBetout(ctx, tx, c.GetOwnerId(), r.ID, req.GetId())
		if err != nil {
			return err
		}
		if st == "cancelled" {
			return status.Error(codes.FailedPrecondition, "โพยใบนี้ยกเลิกไปแล้ว")
		}
		if method == "web" {
			if err := s.revertTransfer(ctx, tx, req.GetId(), now); err != nil {
				return err
			}
		}
		if st == "sent" {
			if err := addSent(ctx, tx, r.ID, lines, -1); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE betout_lines SET original_amount = amount, amount = 0,
			discount_amount = IF(discount_amount IS NULL, NULL, 0), payout_if_win = IF(payout_if_win IS NULL, NULL, 0), is_changed = 1
			WHERE betout_id = ?`, req.GetId()); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE betouts SET status = 'cancelled', cancelled_at = ?, cancelled_by_user_id = ? WHERE id = ?`, now, c.GetId(), req.GetId())
		return err
	})
	if err != nil {
		return nil, s.fail("cancel", err)
	}
	return &dbv1.CancelBetoutResponse{}, nil
}

// ------------------------------------------------------------------ สรุปตามเจ้ามือ

type dsums struct{ amount, disc, win money.Cents }

func (a *dsums) add(b dsums) {
	a.amount += b.amount
	a.disc += b.disc
	a.win += b.win
}

func parse3(dst *dsums, a, d, w string) error {
	var err error
	if dst.amount, err = money.Parse(a); err != nil {
		return err
	}
	if dst.disc, err = money.Parse(d); err != nil {
		return err
	}
	dst.win, err = money.Parse(w)
	return err
}

// DealerSummary สรุปรายเจ้ามือ (เฉพาะใบที่ส่งแล้ว ยอดตามราคาที่ตรึงตอนส่ง)
func (s *Service) DealerSummary(ctx context.Context, req *dbv1.DealerSummaryRequest) (*dbv1.DealerSummaryResponse, error) {
	c := req.GetCaller()
	if err := access.Admin(c, PermView); err != nil {
		return nil, err
	}
	now := s.now()
	r, err := rounds.LoadView(ctx, s.db, c.GetOwnerId(), req.GetRoundId(), now)
	if err != nil {
		return nil, s.fail("summary.round", err)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT d.id, ANY_VALUE(`+dealerName+`) AS dname, ANY_VALUE(d.kind),
			(SELECT COUNT(*) FROM betouts x WHERE x.round_id = ? AND x.dealer_id = d.id),
			COUNT(DISTINCT b.id), SUM(l.amount), SUM(IFNULL(l.discount_amount, 0)), SUM(IF(l.is_win = 1, IFNULL(l.payout_if_win, 0), 0))
		FROM betouts b JOIN betout_lines l ON l.betout_id = b.id JOIN dealers d ON d.id = b.dealer_id LEFT JOIN owners tow ON tow.id = d.target_owner_id
		WHERE b.round_id = ? AND b.owner_id = ? AND b.status = 'sent'
		GROUP BY d.id ORDER BY dname, d.id`, r.ID, r.ID, c.GetOwnerId())
	if err != nil {
		return nil, s.fail("summary", err)
	}
	defer rows.Close()
	res := &dbv1.DealerSummaryResponse{Round: r.Proto(c.GetRole(), now)}
	for rows.Next() {
		row := &dbv1.DealerSummaryRow{Dealer: &dbv1.Dealer{}}
		var kind, a, d, w string
		var v dsums
		if err := rows.Scan(&row.Dealer.Id, &row.Dealer.Name, &kind, &row.Tickets, &row.Sent, &a, &d, &w); err != nil {
			return nil, s.fail("summary.scan", err)
		}
		if err := parse3(&v, a, d, w); err != nil {
			return nil, s.fail("summary.parse", err)
		}
		row.Dealer.InSystem = kind == "in_system"
		row.Total, row.Net, row.Win = money.Format(v.amount), money.Format(v.amount-v.disc), money.Format(v.win)
		res.Rows = append(res.Rows, row)
	}
	if err := rows.Err(); err != nil {
		return nil, s.fail("summary.rows", err)
	}
	return res, nil
}

func typeSum(bt uint32, v dsums) *dbv1.TypeSum {
	return &dbv1.TypeSum{BetType: bt, Accepted: money.Format(v.amount), Discount: money.Format(v.disc), Win: money.Format(v.win),
		Summary: money.Format(v.amount - v.disc - v.win)}
}

// DealerDetail ตามประเภท / รายใบ / ต่อเลข ของเจ้ามือคนเดียว
func (s *Service) DealerDetail(ctx context.Context, req *dbv1.DealerDetailRequest) (*dbv1.DealerDetailResponse, error) {
	c := req.GetCaller()
	if err := access.Admin(c, PermView); err != nil {
		return nil, err
	}
	now := s.now()
	r, err := rounds.LoadView(ctx, s.db, c.GetOwnerId(), req.GetRoundId(), now)
	if err != nil {
		return nil, s.fail("detail.round", err)
	}
	res := &dbv1.DealerDetailResponse{Round: r.Proto(c.GetRole(), now), Dealer: &dbv1.Dealer{}}
	var kind string
	err = s.db.QueryRowContext(ctx, `SELECT d.id, `+dealerName+`, d.kind FROM dealers d LEFT JOIN owners tow ON tow.id = d.target_owner_id
		WHERE d.id = ? AND d.owner_id = ?`, req.GetDealerId(), c.GetOwnerId()).Scan(&res.Dealer.Id, &res.Dealer.Name, &kind)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errDealer
	}
	if err != nil {
		return nil, s.fail("detail.dealer", err)
	}
	res.Dealer.InSystem = kind == "in_system"

	rows, err := s.db.QueryContext(ctx, `SELECT b.id, (SELECT COUNT(*) FROM betouts x WHERE x.round_id = b.round_id AND x.id <= b.id), b.sent_at,
			l.bet_type_id, l.number, l.amount, IFNULL(l.discount_amount, 0), IF(l.is_win = 1, IFNULL(l.payout_if_win, 0), 0)
		FROM betouts b JOIN betout_lines l ON l.betout_id = b.id
		WHERE b.round_id = ? AND b.owner_id = ? AND b.status = 'sent' AND b.dealer_id = ? ORDER BY b.id, l.id`, r.ID, c.GetOwnerId(), req.GetDealerId())
	if err != nil {
		return nil, s.fail("detail", err)
	}
	defer rows.Close()
	byType := make([]dsums, 11)
	byTicket := map[uint64]*dbv1.DealerTicket{}
	ticketSums := map[uint64]*dsums{}
	var order []uint64
	type nk struct {
		bt     uint8
		number string
	}
	byNumber := map[nk]money.Cents{}
	for rows.Next() {
		var (
			id      uint64
			no      uint32
			sent    sql.NullTime
			bt      uint8
			number  string
			a, d, w string
			v       dsums
		)
		if err := rows.Scan(&id, &no, &sent, &bt, &number, &a, &d, &w); err != nil {
			return nil, s.fail("detail.scan", err)
		}
		if err := parse3(&v, a, d, w); err != nil {
			return nil, s.fail("detail.parse", err)
		}
		if bt >= 1 && bt <= 10 {
			byType[bt].add(v)
		}
		if _, ok := byTicket[id]; !ok {
			t := &dbv1.DealerTicket{Id: id, No: no}
			if sent.Valid {
				t.SentAt = iso(sent.Time)
			}
			byTicket[id], ticketSums[id] = t, &dsums{}
			order = append(order, id)
		}
		ticketSums[id].add(v)
		if bt <= 8 {
			byNumber[nk{bt, number}] += v.amount
		}
	}
	if err := rows.Err(); err != nil {
		return nil, s.fail("detail.rows", err)
	}
	var total dsums
	for bt := 1; bt <= 10; bt++ {
		res.ByType = append(res.ByType, typeSum(uint32(bt), byType[bt]))
		total.add(byType[bt])
	}
	res.Total = typeSum(0, total)
	for _, id := range order {
		t, v := byTicket[id], ticketSums[id]
		t.Total, t.Net, t.Win = money.Format(v.amount), money.Format(v.amount-v.disc), money.Format(v.win)
		res.Tickets = append(res.Tickets, t)
	}
	for bt := uint8(1); bt <= 8; bt++ {
		col := &dbv1.NumberColumn{BetType: uint32(bt)}
		var colTotal money.Cents
		type e struct {
			n string
			a money.Cents
		}
		var list []e
		for k, a := range byNumber {
			if k.bt == bt {
				list = append(list, e{k.number, a})
			}
		}
		sort.Slice(list, func(i, j int) bool {
			if list[i].a != list[j].a {
				return list[i].a > list[j].a
			}
			return list[i].n < list[j].n
		})
		for _, x := range list {
			col.Entries = append(col.Entries, &dbv1.NumberAmount{Number: x.n, Amount: money.Format(x.a)})
			colTotal += x.a
		}
		col.Total = money.Format(colTotal)
		res.Numbers = append(res.Numbers, col)
	}
	return res, nil
}
