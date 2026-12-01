package roundadmin

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	dbv1 "github.com/Roger-Rogue/ezcut-db/gen/ezcut/db/v1"
	"github.com/Roger-Rogue/ezcut-db/internal/access"
	"github.com/Roger-Rogue/ezcut-db/internal/money"
	"github.com/Roger-Rogue/ezcut-db/internal/rounds"
	"github.com/Roger-Rogue/ezcut-db/internal/store"
)

// PermLimits สิทธิ์พนักงานของหน้าเลขเต็ม เลขอั้น (menus.code lottery_full)
const PermLimits = "lottery_full"

// MaxLimitNumbers เลขทั้งหมดที่ตั้งได้ต่องวด (3 ตัวทุกประเภททุกเลข = 6,000 เผื่อไว้)
const MaxLimitNumbers = 20000

// จำนวนหลักของแต่ละประเภท (bet_types.digits)
var digits = [...]int{0, 3, 3, 2, 2, 1, 3, 2, 1, 3, 3}

func isTod(bt uint32) bool { return bt == 2 || bt == 4 }

// normalize เลขโต๊ดเรียงหลัก เช่น 946 → 469 (ระบบเดิม ToadNumber::normalizeList)
func normalize(bt uint32, n string) string {
	if !isTod(bt) {
		return n
	}
	b := []byte(n)
	sort.Slice(b, func(i, j int) bool { return b[i] < b[j] })
	return string(b)
}

func checkNumber(bt uint32, n string) (string, error) {
	if bt < 1 || bt >= uint32(len(digits)) {
		return "", status.Error(codes.InvalidArgument, "ประเภทไม่ถูกต้อง")
	}
	n = strings.TrimSpace(n)
	if len(n) != digits[bt] || strings.Trim(n, "0123456789") != "" {
		return "", status.Error(codes.InvalidArgument, fmt.Sprintf("เลข %s จำนวนหลักไม่ตรงกับประเภท", n))
	}
	return normalize(bt, n), nil
}

// GetLimits เลขที่เจ้าของตั้งของงวดปัจจุบัน
func (s *Service) GetLimits(ctx context.Context, req *dbv1.GetLimitsRequest) (*dbv1.GetLimitsResponse, error) {
	c := req.GetCaller()
	if err := access.Admin(c, PermLimits); err != nil {
		return nil, err
	}
	r, err := rounds.LoadView(ctx, s.db, c.GetOwnerId(), req.GetRoundId(), s.now())
	if err != nil {
		return nil, s.fail("limits.round", err)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT bet_type_id, number, kind, pay_pct, pay_rate FROM round_number_limits
		WHERE round_id = ? ORDER BY bet_type_id, kind, pay_rate IS NULL DESC, pay_pct, pay_rate, number`, r.ID)
	if err != nil {
		return nil, s.fail("limits", err)
	}
	defer rows.Close()
	res := &dbv1.GetLimitsResponse{}
	type gk struct {
		bt         uint32
		pct, price string
	}
	reduced := map[gk]*dbv1.LimitGroup{}
	full, watch := map[uint32]*dbv1.TypeNumbers{}, map[uint32]*dbv1.TypeNumbers{}
	addTo := func(m map[uint32]*dbv1.TypeNumbers, list *[]*dbv1.TypeNumbers, bt uint32, n string) {
		t := m[bt]
		if t == nil {
			t = &dbv1.TypeNumbers{BetType: bt}
			m[bt] = t
			*list = append(*list, t)
		}
		t.Numbers = append(t.Numbers, n)
	}
	for rows.Next() {
		var (
			bt         uint32
			n, kind    string
			pct, price sql.NullString
		)
		if err := rows.Scan(&bt, &n, &kind, &pct, &price); err != nil {
			return nil, s.fail("limits.scan", err)
		}
		switch kind {
		case "closed":
			addTo(full, &res.Full, bt, n)
		case "watch":
			addTo(watch, &res.Watch, bt, n)
		default:
			k := gk{bt: bt}
			if price.Valid {
				k.price = fmt2(price.String)
			} else {
				k.pct = "50.00"
				if pct.Valid {
					k.pct = fmt2(pct.String)
				}
			}
			g := reduced[k]
			if g == nil {
				g = &dbv1.LimitGroup{BetType: bt, Kind: dbv1.LimitKind_LIMIT_KIND_REDUCED, PayPct: k.pct, PayFixed: k.price}
				reduced[k] = g
				res.Reduced = append(res.Reduced, g)
			}
			g.Numbers = append(g.Numbers, n)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, s.fail("limits.rows", err)
	}
	return res, nil
}

func fmt2(v string) string {
	c, err := money.Parse(v)
	if err != nil {
		return v
	}
	return money.Format(c)
}

type limitRow struct {
	bt         uint32
	number     string
	kind       string
	pct, price any
}

// SaveLimits แทนที่เลขอั้น / เลขเต็ม / เฝ้าระวังทั้งชุดของงวดปัจจุบัน
func (s *Service) SaveLimits(ctx context.Context, req *dbv1.SaveLimitsRequest) (*dbv1.SaveLimitsResponse, error) {
	c := req.GetCaller()
	if err := access.Admin(c, PermLimits); err != nil {
		return nil, err
	}
	var list []limitRow
	seenReduced := map[string]bool{}
	for _, g := range req.GetReduced() {
		var pct, price any
		switch {
		case strings.TrimSpace(g.GetPayFixed()) != "":
			p, err := money.Parse(g.GetPayFixed())
			if err != nil || p < 0 {
				return nil, status.Error(codes.InvalidArgument, "กรุณากรอกจ่าย(บาท) ของแถวที่เลือกจ่ายเป็นบาท")
			}
			// เหมือนข้อมูลที่ย้ายมา: แบบบาทเก็บ pay_pct 100
			pct, price = "100.00", money.Format(p)
		case strings.TrimSpace(g.GetPayPct()) != "":
			p, err := money.Parse(g.GetPayPct())
			if err != nil || p < 0 || p > 100_00 {
				return nil, status.Error(codes.InvalidArgument, "เปอร์เซ็นต์จ่ายของเลขอั้นต้องอยู่ระหว่าง 0 ถึง 100")
			}
			pct = money.Format(p)
		default:
			pct = "50.00" // ระบบเดิม: ไม่ได้กรอก % = 50
		}
		for _, raw := range g.GetNumbers() {
			n, err := checkNumber(g.GetBetType(), raw)
			if err != nil {
				return nil, err
			}
			key := fmt.Sprintf("%d:%s", g.GetBetType(), n)
			if seenReduced[key] {
				return nil, status.Error(codes.InvalidArgument, "มีเลขซ้ำในประเภทเดียวกัน")
			}
			seenReduced[key] = true
			list = append(list, limitRow{bt: g.GetBetType(), number: n, kind: "reduced", pct: pct, price: price})
		}
	}
	for kind, groups := range map[string][]*dbv1.TypeNumbers{"closed": req.GetFull(), "watch": req.GetWatch()} {
		seen := map[string]bool{}
		for _, g := range groups {
			for _, raw := range g.GetNumbers() {
				n, err := checkNumber(g.GetBetType(), raw)
				if err != nil {
					return nil, err
				}
				key := fmt.Sprintf("%d:%s", g.GetBetType(), n)
				if seen[key] {
					continue // ระบบเดิมเก็บซ้ำได้ ไม่มีผล ที่นี่ตัดซ้ำทิ้ง
				}
				seen[key] = true
				list = append(list, limitRow{bt: g.GetBetType(), number: n, kind: kind})
			}
		}
	}
	if len(list) > MaxLimitNumbers {
		return nil, status.Error(codes.InvalidArgument, "จำนวนเลขมากเกินไป")
	}
	now := s.now()
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		// ล็อกงวดแบบแชร์: ปิดรับ/ยกเลิกพร้อมกันต้องรอ แต่การบันทึกโพยทำต่อได้
		var roundID uint64
		var st string
		err := tx.QueryRowContext(ctx, `SELECT r.id, r.status FROM owners o JOIN rounds r ON r.id = o.current_round_id WHERE o.id = ? FOR SHARE`, c.GetOwnerId()).
			Scan(&roundID, &st)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && st == "cancelled") {
			return rounds.ErrNoRound
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM round_number_limits WHERE round_id = ?`, roundID); err != nil {
			return err
		}
		for start := 0; start < len(list); start += 500 {
			end := min(start+500, len(list))
			args := make([]any, 0, (end-start)*8)
			for _, l := range list[start:end] {
				args = append(args, roundID, l.bt, l.number, l.kind, l.pct, l.price, now, c.GetId())
			}
			marks := strings.Repeat(",(?,?,?,?,?,?,?,?)", end-start)[1:]
			if _, err := tx.ExecContext(ctx, `INSERT INTO round_number_limits (round_id, bet_type_id, number, kind, pay_pct, pay_rate, created_at, created_by_user_id)
				VALUES `+marks, args...); err != nil {
				return err
			}
		}
		return s.audit(ctx, tx, c, "round.limits", roundID, map[string]any{"count": len(list)}, now)
	})
	if err != nil {
		return nil, s.fail("limits.save", err)
	}
	return &dbv1.SaveLimitsResponse{}, nil
}
