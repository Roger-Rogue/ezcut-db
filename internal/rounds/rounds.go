// Package rounds งวดหวย (ezcut.db.v1.RoundService) และกติกาว่าใครบันทึกโพยได้ตอนไหน
//
// กติกาตามระบบเดิม (ApiController::saveTicket / saveTicketUser / ExecuteService::setLotteryHeader อ่านล่าสุด 29 พ.ย. 2569 commit 0675e12)
// และที่ตัดสินไว้ 18 พ.ย. (docs/ezcut_db_design.md หัวข้อ "กติกาที่ต้องเหมือนระบบเดิม"):
//   - ตรวจผลแล้ว / ยกเลิก: ห้ามทุกคน
//   - เจ้าของ: บันทึกได้ทั้งตอนเปิดรับและปิดรับ ไม่สนเวลาปิดรับ
//   - คนอื่น: ต้องเปิดรับพนักงานอยู่ (staff_can_bet) และถ้าตั้งปิดอัตโนมัติ ต้องยังไม่เลยเวลาปิดรับ
//     (ระบบเดิมเช็กเวลาเฉพาะตอนสถานะเปิดรับ หลังปิดอัตโนมัติจึงยังยิง API แทงได้ ระบบใหม่ปิดช่องนี้)
//   - เจ้าของกดปิดรับชั่วคราว: คนอื่นแทงไม่ได้
//   - ตั้งปิดอัตโนมัติและเลยเวลาแล้ว: สถานะเปลี่ยนเป็นปิดรับตอนมีคนเปิดหน้า (เหมือน setLotteryHeader) และล้างการปิดชั่วคราว
package rounds

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	dbv1 "github.com/Roger-Rogue/ezcut-db/gen/ezcut/db/v1"
	"github.com/Roger-Rogue/ezcut-db/internal/store"
)

// Row งวด 1 แถว (เฉพาะช่องที่ใช้ตัดสิน)
type Row struct {
	ID          uint64
	OwnerID     uint64
	PeriodDate  time.Time
	CloseAt     time.Time
	AutoClose   bool
	Status      string // open, closed, checked, cancelled
	StaffCanBet bool
	TempClosed  bool
	AIScan      bool
}

// ข้อความตามระบบเดิม
const (
	MsgClosed     = "ไม่สามารถแทงได้ เนื่องจากหวยปิดรับแล้ว"
	MsgPastClose  = "ไม่สามารถแทงได้ เนื่องจากเลยเวลาปิดรับแล้ว"
	MsgTempClosed = "ระบบปิดรับชั่วคราว กรุณาลองใหม่ภายหลัง"
)

// CanBet ผู้ที่มี role นี้บันทึกโพยในงวดนี้ได้ไหม (ได้ = ข้อความว่าง)
func CanBet(role dbv1.Role, r *Row, now time.Time) (bool, string) {
	if r.Status != "open" && r.Status != "closed" {
		return false, MsgClosed
	}
	if role == dbv1.Role_ROLE_OWNER {
		return true, ""
	}
	if !r.StaffCanBet {
		return false, MsgClosed
	}
	if r.AutoClose && !now.Before(r.CloseAt) {
		return false, MsgPastClose
	}
	if r.Status == "open" && r.TempClosed {
		return false, MsgTempClosed
	}
	return true, ""
}

// Querier sql.DB หรือ sql.Tx
type Querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// LoadCurrent งวดปัจจุบันของเจ้าของ (nil = ไม่มี) ปิดอัตโนมัติถ้าเลยเวลาแล้ว
func LoadCurrent(ctx context.Context, q Querier, ownerID uint64, now time.Time) (*Row, error) {
	var r Row
	err := q.QueryRowContext(ctx, `
		SELECT r.id, r.owner_id, r.period_date, r.close_at, r.auto_close, r.status, r.staff_can_bet, r.is_temp_closed, r.ai_scan_enabled
		FROM owners o JOIN rounds r ON r.id = o.current_round_id WHERE o.id = ?`, ownerID).
		Scan(&r.ID, &r.OwnerID, &r.PeriodDate, &r.CloseAt, &r.AutoClose, &r.Status, &r.StaffCanBet, &r.TempClosed, &r.AIScan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if r.Status == "open" && r.AutoClose && !now.Before(r.CloseAt) {
		// closed_by_user_id ว่าง = ปิดอัตโนมัติ (ระบบเดิมจด close_by = 'อัตโนมัติ')
		if _, err := q.ExecContext(ctx, `
			UPDATE rounds SET status = 'closed', closed_at = ?, closed_by_user_id = NULL, is_temp_closed = 0
			WHERE id = ? AND status = 'open'`, now, r.ID); err != nil {
			return nil, err
		}
		r.Status, r.TempClosed = "closed", false
	}
	return &r, nil
}

// ErrNoRound ไม่มีงวดให้ดู/จัดการ (ข้อความของหน้าดูเลขทั้งหมดในระบบเดิม)
var ErrNoRound = func() error {
	const msg = "ไม่มีหวยเปิดอยู่ กรุณาเปิดหวยก่อน"
	st, err := status.New(codes.FailedPrecondition, msg).WithDetails(&errdetails.ErrorInfo{Reason: "ROUND_CLOSED", Domain: "ezcut-db"})
	if err != nil {
		return status.Error(codes.FailedPrecondition, msg)
	}
	return st.Err()
}()

// LoadActive งวดปัจจุบันสำหรับหน้าฝั่งเจ้าของ (ดูเลขทั้งหมด คิวโพย) งวดที่ยกเลิกแล้วหรือไม่มีงวด = ErrNoRound
func LoadActive(ctx context.Context, q Querier, ownerID uint64, now time.Time) (*Row, error) {
	r, err := LoadCurrent(ctx, q, ownerID, now)
	if err != nil {
		return nil, err
	}
	if r == nil || r.Status == "cancelled" {
		return nil, ErrNoRound
	}
	return r, nil
}

// ErrRoundNotFound งวดที่ขอไม่มี หรือไม่ใช่ของเว็บผู้เรียก
var ErrRoundNotFound = status.Error(codes.NotFound, "ไม่พบงวดนี้")

// LoadView งวดที่หน้าฝั่งเจ้าของจะแสดง: roundID 0 = งวดปัจจุบัน (LoadActive), อื่น ๆ = งวดของเว็บนี้ตาม id
// (โหมดดูย้อนหลังของระบบเดิม Session cl_id_his อ่านอย่างเดียว ผู้เรียกต้องไม่ให้เขียนเมื่อไม่ใช่งวดปัจจุบัน)
func LoadView(ctx context.Context, q Querier, ownerID, roundID uint64, now time.Time) (*Row, error) {
	if roundID == 0 {
		return LoadActive(ctx, q, ownerID, now)
	}
	var r Row
	err := q.QueryRowContext(ctx, `SELECT id, owner_id, period_date, close_at, auto_close, status, staff_can_bet, is_temp_closed, ai_scan_enabled
		FROM rounds WHERE id = ? AND owner_id = ?`, roundID, ownerID).
		Scan(&r.ID, &r.OwnerID, &r.PeriodDate, &r.CloseAt, &r.AutoClose, &r.Status, &r.StaffCanBet, &r.TempClosed, &r.AIScan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrRoundNotFound
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

var statusOf = map[string]dbv1.RoundStatus{
	"open": dbv1.RoundStatus_ROUND_STATUS_OPEN, "closed": dbv1.RoundStatus_ROUND_STATUS_CLOSED,
	"checked": dbv1.RoundStatus_ROUND_STATUS_CHECKED, "cancelled": dbv1.RoundStatus_ROUND_STATUS_CANCELLED,
}

// Proto งวดสำหรับผู้เรียกที่มี role นี้
func (r *Row) Proto(role dbv1.Role, now time.Time) *dbv1.Round {
	ok, _ := CanBet(role, r, now)
	return &dbv1.Round{
		Id: r.ID, PeriodDate: r.PeriodDate.Format("2006-01-02"), CloseAt: r.CloseAt.In(store.Bangkok).Format(time.RFC3339),
		Status: statusOf[r.Status], AcceptingBets: ok, AiScan: r.AIScan, AutoClose: r.AutoClose, StaffCanBet: r.StaffCanBet, TempClosed: r.TempClosed,
	}
}

// RequireUser ผู้เรียกต้องเป็นผู้ใช้ของเว็บเจ้ามือ (ไม่ใช่ master) และมีเว็บ
func RequireUser(c *dbv1.Caller) error {
	if c.GetOwnerId() == 0 || c.GetRole() == dbv1.Role_ROLE_MASTER || c.GetRole() == dbv1.Role_ROLE_UNSPECIFIED {
		return status.Error(codes.PermissionDenied, "ไม่มีสิทธิ์ทำรายการนี้")
	}
	return nil
}

// Service บริการงวด
type Service struct {
	dbv1.UnimplementedRoundServiceServer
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

// GetCurrentRound งวดปัจจุบัน
func (s *Service) GetCurrentRound(ctx context.Context, req *dbv1.GetCurrentRoundRequest) (*dbv1.GetCurrentRoundResponse, error) {
	c := req.GetCaller()
	if err := RequireUser(c); err != nil {
		return nil, err
	}
	now := s.now()
	r, err := LoadCurrent(ctx, s.db, c.GetOwnerId(), now)
	if err != nil {
		s.log.Error("round", "op", "current", "error", err.Error())
		return nil, status.Error(codes.Internal, "ระบบมีปัญหา!! โปรดกลับมาใช้อีกครั้งภายหลัง")
	}
	if r == nil {
		return &dbv1.GetCurrentRoundResponse{}, nil
	}
	return &dbv1.GetCurrentRoundResponse{Round: r.Proto(c.GetRole(), now)}, nil
}

// LoadPrize ผลรางวัลที่บันทึกไว้ของงวด (ยังไม่ตรวจ = nil)
func LoadPrize(ctx context.Context, q Querier, roundID uint64) (*dbv1.RoundPrize, error) {
	var (
		p              dbv1.RoundPrize
		f1, f2, b1, b2 sql.NullString
		entered        time.Time
	)
	err := q.QueryRowContext(ctx, `SELECT first3, last2, front3_1, front3_2, back3_1, back3_2, entered_at FROM round_results WHERE round_id = ?`, roundID).
		Scan(&p.First3, &p.Last2, &f1, &f2, &b1, &b2, &entered)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	for _, v := range []sql.NullString{f1, f2} {
		if v.Valid {
			p.Front3 = append(p.Front3, v.String)
		}
	}
	for _, v := range []sql.NullString{b1, b2} {
		if v.Valid {
			p.Back3 = append(p.Back3, v.String)
		}
	}
	p.EnteredAt = entered.In(store.Bangkok).Format(time.RFC3339)
	return &p, nil
}

func (s *Service) internal(op string, err error) error {
	if _, ok := status.FromError(err); ok {
		return err
	}
	s.log.Error("round", "op", op, "error", err.Error())
	return status.Error(codes.Internal, "ระบบมีปัญหา!! โปรดกลับมาใช้อีกครั้งภายหลัง")
}

// GetPrize ผลรางวัลของงวด
func (s *Service) GetPrize(ctx context.Context, req *dbv1.GetPrizeRequest) (*dbv1.GetPrizeResponse, error) {
	c := req.GetCaller()
	if err := RequireUser(c); err != nil {
		return nil, err
	}
	now := s.now()
	var r *Row
	var err error
	if req.GetRoundId() == 0 {
		if r, err = LoadCurrent(ctx, s.db, c.GetOwnerId(), now); err != nil {
			return nil, s.internal("prize.round", err)
		}
		if r == nil {
			return &dbv1.GetPrizeResponse{}, nil
		}
	} else {
		r = &Row{}
		err = s.db.QueryRowContext(ctx, `SELECT id, owner_id, period_date, close_at, auto_close, status, staff_can_bet, is_temp_closed, ai_scan_enabled
			FROM rounds WHERE id = ? AND owner_id = ?`, req.GetRoundId(), c.GetOwnerId()).
			Scan(&r.ID, &r.OwnerID, &r.PeriodDate, &r.CloseAt, &r.AutoClose, &r.Status, &r.StaffCanBet, &r.TempClosed, &r.AIScan)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, status.Error(codes.NotFound, "ไม่พบงวดนี้")
		}
		if err != nil {
			return nil, s.internal("prize.round", err)
		}
	}
	res := &dbv1.GetPrizeResponse{Round: r.Proto(c.GetRole(), now)}
	if res.Prize, err = LoadPrize(ctx, s.db, r.ID); err != nil {
		return nil, s.internal("prize", err)
	}
	return res, nil
}

// ListRounds งวดที่ผ่านมา
func (s *Service) ListRounds(ctx context.Context, req *dbv1.ListRoundsRequest) (*dbv1.ListRoundsResponse, error) {
	c := req.GetCaller()
	if err := RequireUser(c); err != nil {
		return nil, err
	}
	limit := req.GetLimit()
	if limit == 0 {
		limit = 4
	}
	limit = min(limit, 50)
	q := `SELECT r.id, r.owner_id, r.period_date, r.close_at, r.auto_close, r.status, r.staff_can_bet, r.is_temp_closed, r.ai_scan_enabled,
			COALESCE(r.checked_at, r.cancelled_at, r.closed_at)
		FROM rounds r JOIN owners o ON o.id = r.owner_id WHERE r.owner_id = ? AND r.status <> 'open'`
	args := []any{c.GetOwnerId()}
	if req.GetHistoryOnly() {
		q += ` AND (o.current_round_id IS NULL OR r.id <> o.current_round_id)`
	}
	for _, d := range []struct {
		v, op string
	}{{req.GetFrom(), ">="}, {req.GetTo(), "<="}} {
		if d.v == "" {
			continue
		}
		if _, err := time.Parse("2006-01-02", d.v); err != nil {
			return nil, status.Error(codes.InvalidArgument, "วันที่ไม่ถูกต้อง")
		}
		q += ` AND r.period_date ` + d.op + ` ?` // op มาจากค่าคงที่ในโค้ด
		args = append(args, d.v)
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY r.period_date DESC, r.id DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, s.internal("rounds", err)
	}
	defer rows.Close()
	now := s.now()
	res := &dbv1.ListRoundsResponse{}
	for rows.Next() {
		var r Row
		var ended sql.NullTime
		if err := rows.Scan(&r.ID, &r.OwnerID, &r.PeriodDate, &r.CloseAt, &r.AutoClose, &r.Status, &r.StaffCanBet, &r.TempClosed, &r.AIScan, &ended); err != nil {
			return nil, s.internal("rounds.scan", err)
		}
		p := r.Proto(c.GetRole(), now)
		if ended.Valid {
			p.EndedAt = ended.Time.In(store.Bangkok).Format(time.RFC3339)
		}
		res.Rounds = append(res.Rounds, p)
	}
	if err := rows.Err(); err != nil {
		return nil, s.internal("rounds.rows", err)
	}
	return res, nil
}
