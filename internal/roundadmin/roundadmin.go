// Package roundadmin หน้าสถานะหวยของเจ้าของ (ezcut.db.v1.RoundAdminService): ดูสถานะ เปิดหวย ปิดรับ ปิดชั่วคราว
// เปิด/ปิดรับพนักงาน ย้อนไปตรวจเลขใหม่ ปิดงวด ยกเลิก เปิดใช้ AI สแกนโพย
//
// กติกาตามระบบเดิม (ApiController::saveCreateLottery / updateStatusCreateLottery / updateTempCloseLottery /
// updateUserGetTicketLottery / reopenLotteryCheck / enableAiScan และ App\Support\Lottery*Policy อ่านล่าสุด 1 ธ.ค. 2569 commit 435db7f)
//
// ทุกปุ่มล็อกแถวเจ้าของ + งวดแบบ FOR UPDATE ก่อนเช็กสถานะ: การบันทึกโพยที่ทำอยู่ (ล็อก FOR SHARE) ต้องจบก่อน
// และหลังปิดรับแล้วจะไม่มีโพยใหม่หลุดเข้ามา
package roundadmin

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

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
	// PermGame สิทธิ์พนักงานของหน้าสถานะหวย (menus.code lottery_game)
	PermGame = "lottery_game"
	// PermReopen สิทธิ์พนักงานที่กด "แก้ไขโพยและตรวจเลขใหม่" ได้ (ระบบเดิม LotteryReopenPolicy::PERMISSION_PATH)
	PermReopen = "lottery_reopen"
	// CancelWindow ยกเลิกหวยได้ภายในเวลานี้หลังเปิด (ระบบเดิม LotteryCancelPolicy 6 ชั่วโมง)
	CancelWindow = 6 * time.Hour
	// AIScanPrice เครดิตที่หักต่องวดเมื่อเปิดใช้ AI สแกนโพย (ระบบเดิม LotteryAiScanPolicy::PRICE)
	AIScanPrice money.Cents = 2000_00
)

var (
	errInternal  = status.Error(codes.Internal, "ระบบมีปัญหา!! โปรดกลับมาใช้อีกครั้งภายหลัง")
	errOwnerOnly = status.Error(codes.PermissionDenied, "ทำรายการนี้ได้เฉพาะเจ้าของ")
)

func precond(msg string) error { return status.Error(codes.FailedPrecondition, msg) }

// Service บริการหน้าสถานะหวย
type Service struct {
	dbv1.UnimplementedRoundAdminServiceServer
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
	s.log.Error("roundadmin", "op", op, "error", err.Error())
	return errInternal
}

func canCancel(statusName string, created, now time.Time) bool {
	return (statusName == "open" || statusName == "closed") && now.Before(created.Add(CancelWindow))
}

func isoOrEmpty(t sql.NullTime) string {
	if !t.Valid {
		return ""
	}
	return t.Time.In(store.Bangkok).Format(time.RFC3339)
}

// ------------------------------------------------------------------ GetRoundStatus

// GetRoundStatus งวดปัจจุบันและสถิติของหน้าสถานะหวย
func (s *Service) GetRoundStatus(ctx context.Context, req *dbv1.GetRoundStatusRequest) (*dbv1.GetRoundStatusResponse, error) {
	c := req.GetCaller()
	if err := access.Admin(c, PermGame); err != nil {
		return nil, err
	}
	now := s.now()
	r, err := rounds.LoadCurrent(ctx, s.db, c.GetOwnerId(), now)
	if err != nil {
		return nil, s.fail("status.round", err)
	}
	// ดูย้อนหลัง (งวดอื่นที่ไม่ใช่งวดปัจจุบัน): แสดงข้อมูลอย่างเดียว ไม่มีปุ่มยกเลิก/ย้อนตรวจ
	history := req.GetRoundId() != 0 && (r == nil || r.ID != req.GetRoundId())
	if history {
		if r, err = rounds.LoadView(ctx, s.db, c.GetOwnerId(), req.GetRoundId(), now); err != nil {
			return nil, s.fail("status.view", err)
		}
	} else if r == nil || r.Status == "cancelled" {
		return &dbv1.GetRoundStatusResponse{}, nil
	}
	d := &dbv1.RoundStatusDetail{Round: r.Proto(c.GetRole(), now), AiScanPrice: money.Format(AIScanPrice)}
	var (
		created             time.Time
		closedAt            sql.NullTime
		createdBy, closedBy sql.NullString
		isTest              bool
	)
	err = s.db.QueryRowContext(ctx, `SELECT r.created_at, cu.name, r.closed_at, zu.name, o.is_test
		FROM rounds r JOIN owners o ON o.id = r.owner_id
		LEFT JOIN users cu ON cu.id = r.created_by_user_id LEFT JOIN users zu ON zu.id = r.closed_by_user_id
		WHERE r.id = ?`, r.ID).Scan(&created, &createdBy, &closedAt, &closedBy, &isTest)
	if err != nil {
		return nil, s.fail("status.detail", err)
	}
	d.CreatedAt, d.CreatedBy = created.In(store.Bangkok).Format(time.RFC3339), createdBy.String
	d.ClosedAt, d.ClosedBy = isoOrEmpty(closedAt), closedBy.String
	d.CanCancel = !history && canCancel(r.Status, created, now)
	d.CanReopen = !history && r.Status == "checked" && access.Has(c, PermReopen)
	d.AiScanAvailable = !history && !isTest

	var total string
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(accepted_amount), 0) FROM round_number_totals WHERE round_id = ?`, r.ID).Scan(&total); err != nil {
		return nil, s.fail("status.total", err)
	}
	tc, err := money.Parse(total)
	if err != nil {
		return nil, s.fail("status.total", err)
	}
	d.Total = money.Format(tc)
	// ระบบเดิม getDataLotteryGame: รอรับ = รอยืนยัน, รับแล้ว = รับแล้ว + แก้ไข, ผู้เล่น = คนที่มีโพยที่ไม่ถูกคืน
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(status = 'pending'), 0), COALESCE(SUM(status IN ('accepted','edited')), 0),
			COUNT(DISTINCT IF(status <> 'returned', user_id, NULL))
		FROM tickets WHERE round_id = ?`, r.ID).Scan(&d.PendingTickets, &d.AcceptedTickets, &d.Players); err != nil {
		return nil, s.fail("status.tickets", err)
	}
	if d.Prize, err = rounds.LoadPrize(ctx, s.db, r.ID); err != nil {
		return nil, s.fail("status.prize", err)
	}
	if d.Limits, err = bets.RoundLimits(ctx, s.db, c.GetOwnerId(), r.ID); err != nil {
		return nil, s.fail("status.limits", err)
	}
	return &dbv1.GetRoundStatusResponse{Status: d}, nil
}

// ------------------------------------------------------------------ CreateRound

// CreateRound เปิดหวยงวดใหม่
func (s *Service) CreateRound(ctx context.Context, req *dbv1.CreateRoundRequest) (*dbv1.CreateRoundResponse, error) {
	c := req.GetCaller()
	if err := access.Admin(c, PermGame); err != nil {
		return nil, err
	}
	period, err := time.ParseInLocation("2006-01-02", req.GetPeriodDate(), store.Bangkok)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "วันที่งวดไม่ถูกต้อง")
	}
	clock, err := time.ParseInLocation("15:04", req.GetCloseTime(), store.Bangkok)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "เวลาปิดรับไม่ถูกต้อง")
	}
	closeAt := time.Date(period.Year(), period.Month(), period.Day(), clock.Hour(), clock.Minute(), 0, 0, store.Bangkok)
	now := s.now()
	var res *dbv1.CreateRoundResponse
	err = store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		var (
			curID     sql.NullInt64
			curStatus sql.NullString
			isTest    bool
			credit    string
		)
		err := tx.QueryRowContext(ctx, `SELECT o.current_round_id, r.status, o.is_test, o.credit_balance
			FROM owners o LEFT JOIN rounds r ON r.id = o.current_round_id WHERE o.id = ? FOR UPDATE`, c.GetOwnerId()).
			Scan(&curID, &curStatus, &isTest, &credit)
		if errors.Is(err, sql.ErrNoRows) {
			return access.ErrDenied
		}
		if err != nil {
			return err
		}
		if curID.Valid && curStatus.String != "cancelled" {
			return precond("ยังมีงวดที่เปิดอยู่ ต้องปิดงวดก่อนเปิดงวดใหม่")
		}
		// ระบบทดสอบไม่มีตัวเลือกนี้ ถ้าส่งมาก็ไม่เปิดใช้และไม่หักเครดิต (เหมือนระบบเดิม)
		aiScan := req.GetAiScan() && !isTest
		if aiScan {
			cc, err := money.Parse(credit)
			if err != nil {
				return err
			}
			if cc < AIScanPrice {
				return precond("เครดิตไม่เพียงพอสำหรับใช้ AI สแกนโพย (ต้องใช้ 2,000 เครดิต)")
			}
		}
		id := s.ids.Next()
		st, closedAt := "open", any(nil)
		if now.After(closeAt) {
			// เลยเวลาปิดรับแล้ว: เปิดเป็นปิดรับ (ระบบเดิม close_by = อัตโนมัติ)
			st, closedAt = "closed", now
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO rounds (id, owner_id, period_date, close_at, auto_close, status, staff_can_bet,
			created_at, created_by_user_id, closed_at) VALUES (?, ?, ?, ?, ?, ?, 1, ?, ?, ?)`,
			id, c.GetOwnerId(), period.Format("2006-01-02"), closeAt, req.GetAutoClose(), st, now, c.GetId(), closedAt); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE owners SET current_round_id = ? WHERE id = ?`, id, c.GetOwnerId()); err != nil {
			return err
		}
		msg := "เปิดหวยสำเร็จ"
		if aiScan {
			if err := s.chargeAIScan(ctx, tx, c, id, now); err != nil {
				return err
			}
			msg += " และเปิดใช้ AI สแกนโพยสำเร็จ (หักเครดิต 2,000)"
		}
		if err := s.audit(ctx, tx, c, "round.create", id, map[string]any{"period_date": period.Format("2006-01-02"), "close_at": closeAt.Format(time.RFC3339),
			"auto_close": req.GetAutoClose(), "ai_scan": aiScan}, now); err != nil {
			return err
		}
		r := &rounds.Row{ID: id, OwnerID: c.GetOwnerId(), PeriodDate: period, CloseAt: closeAt, AutoClose: req.GetAutoClose(), Status: st,
			StaffCanBet: true, AIScan: aiScan}
		res = &dbv1.CreateRoundResponse{Round: r.Proto(c.GetRole(), now), Message: msg}
		return nil
	})
	if err != nil {
		return nil, s.fail("create", err)
	}
	return res, nil
}

// chargeAIScan หักเครดิตเจ้าของ + บันทึก credit_ledger + เปิดใช้ในงวด (ต้องล็อกแถวเจ้าของไว้แล้ว)
func (s *Service) chargeAIScan(ctx context.Context, tx *sql.Tx, c *dbv1.Caller, roundID uint64, now time.Time) error {
	var credit string
	if err := tx.QueryRowContext(ctx, `SELECT credit_balance FROM owners WHERE id = ?`, c.GetOwnerId()).Scan(&credit); err != nil {
		return err
	}
	cc, err := money.Parse(credit)
	if err != nil {
		return err
	}
	if cc < AIScanPrice {
		return precond("เครดิตไม่เพียงพอ (ต้องใช้ 2,000 เครดิต)")
	}
	after := money.Format(cc - AIScanPrice)
	if _, err := tx.ExecContext(ctx, `UPDATE owners SET credit_balance = ? WHERE id = ?`, after, c.GetOwnerId()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO credit_ledger (id, owner_id, kind, amount, balance_after, round_id, note, created_at, created_by_user_id)
		VALUES (?, ?, 'ai_scan', ?, ?, ?, 'เปิดใช้ AI สแกนโพย', ?, ?)`,
		s.ids.Next(), c.GetOwnerId(), money.Format(-AIScanPrice), after, roundID, now, c.GetId()); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE rounds SET ai_scan_enabled = 1, ai_scan_price = ?, ai_scan_at = ?, ai_scan_by_user_id = ? WHERE id = ?`,
		money.Format(AIScanPrice), now, c.GetId(), roundID)
	return err
}

func (s *Service) audit(ctx context.Context, tx *sql.Tx, c *dbv1.Caller, action string, roundID uint64, detail map[string]any, now time.Time) error {
	var d any
	if detail != nil {
		b, err := json.Marshal(detail)
		if err != nil {
			return err
		}
		d = string(b)
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO audit_logs (id, owner_id, actor_user_id, action, entity, entity_id, detail, created_at)
		VALUES (?, ?, ?, ?, 'round', ?, ?, ?)`, s.ids.Next(), c.GetOwnerId(), c.GetId(), action, roundID, d, now)
	return err
}

// ------------------------------------------------------------------ ChangeRound

var changeName = map[dbv1.RoundChange]string{
	dbv1.RoundChange_ROUND_CHANGE_CLOSE: "round.close", dbv1.RoundChange_ROUND_CHANGE_TEMP_CLOSE: "round.temp_close",
	dbv1.RoundChange_ROUND_CHANGE_TEMP_REOPEN: "round.temp_reopen", dbv1.RoundChange_ROUND_CHANGE_STAFF_ON: "round.staff_on",
	dbv1.RoundChange_ROUND_CHANGE_STAFF_OFF: "round.staff_off", dbv1.RoundChange_ROUND_CHANGE_REOPEN: "round.reopen",
	dbv1.RoundChange_ROUND_CHANGE_FINISH: "round.finish", dbv1.RoundChange_ROUND_CHANGE_CANCEL: "round.cancel",
	dbv1.RoundChange_ROUND_CHANGE_AI_SCAN: "round.ai_scan",
}

// ChangeRound ปุ่มในหน้าสถานะหวย
func (s *Service) ChangeRound(ctx context.Context, req *dbv1.ChangeRoundRequest) (*dbv1.ChangeRoundResponse, error) {
	c := req.GetCaller()
	ch := req.GetChange()
	action, ok := changeName[ch]
	if !ok {
		return nil, status.Error(codes.InvalidArgument, "ไม่รู้จักคำสั่งนี้")
	}
	switch ch {
	case dbv1.RoundChange_ROUND_CHANGE_TEMP_CLOSE, dbv1.RoundChange_ROUND_CHANGE_TEMP_REOPEN,
		dbv1.RoundChange_ROUND_CHANGE_STAFF_ON, dbv1.RoundChange_ROUND_CHANGE_STAFF_OFF:
		if c.GetRole() != dbv1.Role_ROLE_OWNER || c.GetOwnerId() == 0 {
			return nil, errOwnerOnly
		}
	case dbv1.RoundChange_ROUND_CHANGE_REOPEN:
		if err := access.Admin(c, PermReopen); err != nil {
			return nil, err
		}
	default:
		if err := access.Admin(c, PermGame); err != nil {
			return nil, err
		}
	}
	now := s.now()
	var msg string
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		var (
			r       rounds.Row
			created time.Time
			isTest  bool
		)
		err := tx.QueryRowContext(ctx, `SELECT r.id, r.status, r.close_at, r.auto_close, r.is_temp_closed, r.staff_can_bet, r.ai_scan_enabled, r.created_at, o.is_test
			FROM owners o JOIN rounds r ON r.id = o.current_round_id WHERE o.id = ? FOR UPDATE`, c.GetOwnerId()).
			Scan(&r.ID, &r.Status, &r.CloseAt, &r.AutoClose, &r.TempClosed, &r.StaffCanBet, &r.AIScan, &created, &isTest)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && r.Status == "cancelled") {
			return precond("ไม่พบหวยงวดปัจจุบัน")
		}
		if err != nil {
			return err
		}
		if r.Status == "open" && r.AutoClose && !now.Before(r.CloseAt) {
			// เลยเวลาปิดอัตโนมัติแล้ว (ยังไม่มีใครเปิดหน้า) ถือว่าปิดรับแล้ว เหมือน rounds.LoadCurrent
			if _, err := tx.ExecContext(ctx, `UPDATE rounds SET status = 'closed', closed_at = ?, closed_by_user_id = NULL, is_temp_closed = 0 WHERE id = ?`, now, r.ID); err != nil {
				return err
			}
			r.Status, r.TempClosed = "closed", false
		}
		exec := func(q string, args ...any) error {
			_, err := tx.ExecContext(ctx, q, args...)
			return err
		}
		switch ch {
		case dbv1.RoundChange_ROUND_CHANGE_CLOSE:
			if r.Status != "open" {
				return precond("หวยงวดนี้ไม่ได้เปิดรับอยู่")
			}
			msg = "ปิดรับสำเร็จ"
			err = exec(`UPDATE rounds SET status = 'closed', closed_at = ?, closed_by_user_id = ?, is_temp_closed = 0 WHERE id = ?`, now, c.GetId(), r.ID)
		case dbv1.RoundChange_ROUND_CHANGE_TEMP_CLOSE:
			if r.Status != "open" {
				return precond("ปิดรับชั่วคราวได้เฉพาะตอนสถานะเปิดรับแล้ว")
			}
			msg = "ปิดรับชั่วคราวแล้ว ตอนนี้เข้าระบบได้เฉพาะเจ้าของ"
			err = exec(`UPDATE rounds SET is_temp_closed = 1, temp_closed_at = ?, temp_closed_by_user_id = ? WHERE id = ?`, now, c.GetId(), r.ID)
		case dbv1.RoundChange_ROUND_CHANGE_TEMP_REOPEN:
			msg = "เปิดรับอีกครั้งแล้ว ทุกคนเข้าระบบได้ตามปกติ"
			err = exec(`UPDATE rounds SET is_temp_closed = 0, temp_closed_at = ?, temp_closed_by_user_id = ? WHERE id = ?`, now, c.GetId(), r.ID)
		case dbv1.RoundChange_ROUND_CHANGE_STAFF_ON, dbv1.RoundChange_ROUND_CHANGE_STAFF_OFF:
			if r.Status != "open" && r.Status != "closed" {
				return precond("หวยงวดนี้ตรวจเลขแล้ว")
			}
			msg = "บันทึกสำเร็จ"
			err = exec(`UPDATE rounds SET staff_can_bet = ? WHERE id = ?`, ch == dbv1.RoundChange_ROUND_CHANGE_STAFF_ON, r.ID)
		case dbv1.RoundChange_ROUND_CHANGE_REOPEN:
			if r.Status != "checked" {
				return precond("แก้ไขโพยและตรวจเลขใหม่ได้เฉพาะงวดที่ตรวจเลขแล้ว")
			}
			var credit string
			if err := tx.QueryRowContext(ctx, `SELECT credit_balance FROM owners WHERE id = ?`, c.GetOwnerId()).Scan(&credit); err != nil {
				return err
			}
			// ไม่หักเครดิต (ระบบเดิมตั้งแต่ 4 พ.ย. 2569) แต่บันทึกทุกครั้ง ตรวจรอบใหม่จะไม่ตัดค่าบริการซ้ำ
			if err := exec(`UPDATE rounds SET status = 'closed', reopen_count = reopen_count + 1 WHERE id = ?`, r.ID); err != nil {
				return err
			}
			msg = "ย้อนสถานะเป็นปิดรับแล้ว แก้ไขโพยแล้วกดตรวจเลขใหม่ได้"
			err = exec(`INSERT INTO round_reopens (id, round_id, owner_id, fee, balance_after, created_at, created_by_user_id) VALUES (?, ?, ?, 0, ?, ?, ?)`,
				s.ids.Next(), r.ID, c.GetOwnerId(), credit, now, c.GetId())
		case dbv1.RoundChange_ROUND_CHANGE_FINISH:
			if r.Status != "checked" {
				return precond("ต้องตรวจเลขก่อนเปิดหวยใหม่")
			}
			msg = "ปิดงวดแล้ว เปิดหวยงวดใหม่ได้"
			err = exec(`UPDATE owners SET current_round_id = NULL WHERE id = ?`, c.GetOwnerId())
		case dbv1.RoundChange_ROUND_CHANGE_CANCEL:
			if !canCancel(r.Status, created, now) {
				if r.Status == "checked" {
					return precond("ไม่สามารถยกเลิกได้ เนื่องจากหวยงวดนี้ตรวจเลขแล้ว")
				}
				return precond("ไม่สามารถยกเลิกได้ เนื่องจากเปิดหวยมาเกิน 6 ชั่วโมงแล้ว")
			}
			if err := exec(`UPDATE rounds SET status = 'cancelled', cancelled_at = ?, cancelled_by_user_id = ?, is_temp_closed = 0 WHERE id = ?`, now, c.GetId(), r.ID); err != nil {
				return err
			}
			msg = "ยกเลิกสำเร็จ"
			err = exec(`UPDATE owners SET current_round_id = NULL WHERE id = ?`, c.GetOwnerId())
		case dbv1.RoundChange_ROUND_CHANGE_AI_SCAN:
			if r.Status != "open" && r.Status != "closed" {
				return precond("เปิดใช้ AI สแกนโพยได้เฉพาะหวยที่เปิดรับหรือปิดรับอยู่")
			}
			if isTest {
				return precond("ระบบนี้เปิดใช้ AI สแกนโพยไม่ได้")
			}
			if r.AIScan {
				return precond("งวดนี้เปิดใช้ AI สแกนโพยแล้ว")
			}
			msg = "เปิดใช้ AI สแกนโพยสำเร็จ (หักเครดิต 2,000)"
			err = s.chargeAIScan(ctx, tx, c, r.ID, now)
		}
		if err != nil {
			return err
		}
		return s.audit(ctx, tx, c, action, r.ID, nil, now)
	})
	if err != nil {
		return nil, s.fail("change", err)
	}
	return &dbv1.ChangeRoundResponse{Message: msg}, nil
}
