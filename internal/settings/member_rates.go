package settings

import (
	"context"
	"database/sql"
	"strings"

	dbv1 "github.com/Roger-Rogue/ezcut-db/gen/ezcut/db/v1"
	"github.com/Roger-Rogue/ezcut-db/internal/access"
	"github.com/Roger-Rogue/ezcut-db/internal/money"
	"github.com/Roger-Rogue/ezcut-db/internal/store"
)

// PermMemberRates สิทธิ์พนักงานของหน้าราคาสมาชิก (menus.code member_price)
const PermMemberRates = "member_price"

// rateScope ผู้เรียกจัดการราคาของใครได้: เจ้าของ/พนักงาน = สมาชิกทั้งเว็บ (agent = 0), เอเย่นต์ = สมาชิกย่อยของตัวเอง
func rateScope(c *dbv1.Caller) (agent uint64, err error) {
	switch c.GetRole() {
	case dbv1.Role_ROLE_OWNER, dbv1.Role_ROLE_STAFF:
		return 0, access.Admin(c, PermMemberRates)
	case dbv1.Role_ROLE_MEMBER:
		if c.GetOwnerId() == 0 {
			return 0, access.ErrDenied
		}
		return c.GetId(), nil
	}
	return 0, access.ErrDenied
}

// ListMemberRates ราคาสมาชิก
func (s *Service) ListMemberRates(ctx context.Context, req *dbv1.ListMemberRatesRequest) (*dbv1.ListMemberRatesResponse, error) {
	c := req.GetCaller()
	agent, err := rateScope(c)
	if err != nil {
		return nil, err
	}
	q := `SELECT id, code, name, parent_id IS NOT NULL, current_rate_set_id FROM users
		WHERE owner_id = ? AND role IN ('M','S') AND is_active = 1 AND deleted_at IS NULL`
	args := []any{c.GetOwnerId()}
	if agent != 0 {
		q += ` AND parent_id = ?`
		args = append(args, agent)
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY SUBSTRING(code, 2), LEFT(code, 1), id`, args...)
	if err != nil {
		return nil, s.fail("mrates.list", err)
	}
	type row struct {
		r   *dbv1.MemberRates
		set sql.NullInt64
	}
	var list []row
	var sets []any
	for rows.Next() {
		x := row{r: &dbv1.MemberRates{Member: &dbv1.MemberRef{}}}
		if err := rows.Scan(&x.r.Member.Id, &x.r.Member.Code, &x.r.Member.Name, &x.r.IsSub, &x.set); err != nil {
			rows.Close()
			return nil, s.fail("mrates.scan", err)
		}
		if x.set.Valid {
			sets = append(sets, x.set.Int64)
		}
		list = append(list, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, s.fail("mrates.rows", err)
	}
	items := map[int64]map[uint32]*dbv1.PayoutRate{}
	if len(sets) > 0 {
		ir, err := s.db.QueryContext(ctx, `SELECT rate_set_id, bet_type_id, pay_rate, discount_pct FROM rate_set_items WHERE rate_set_id IN (`+
			strings.Repeat(",?", len(sets))[1:]+`)`, sets...)
		if err != nil {
			return nil, s.fail("mrates.items", err)
		}
		for ir.Next() {
			var set int64
			var bt uint32
			var pay, disc string
			if err := ir.Scan(&set, &bt, &pay, &disc); err != nil {
				ir.Close()
				return nil, s.fail("mrates.items", err)
			}
			p, _ := money.Parse(pay)
			d, _ := money.Parse(disc)
			if items[set] == nil {
				items[set] = map[uint32]*dbv1.PayoutRate{}
			}
			items[set][bt] = &dbv1.PayoutRate{BetType: bt, Pay: money.Format(p), DiscountPct: money.Format(d)}
		}
		ir.Close()
		if err := ir.Err(); err != nil {
			return nil, s.fail("mrates.items", err)
		}
	}
	res := &dbv1.ListMemberRatesResponse{}
	for _, x := range list {
		for bt := uint32(1); bt <= betTypes; bt++ {
			r := items[x.set.Int64][bt]
			if r == nil {
				r = &dbv1.PayoutRate{BetType: bt, Pay: "0.00", DiscountPct: "0.00"}
			}
			x.r.Rates = append(x.r.Rates, r)
		}
		res.Rows = append(res.Rows, x.r)
	}
	return res, nil
}

// SaveMemberRates บันทึกราคาให้หลายคน
func (s *Service) SaveMemberRates(ctx context.Context, req *dbv1.SaveMemberRatesRequest) (*dbv1.SaveMemberRatesResponse, error) {
	c := req.GetCaller()
	agent, err := rateScope(c)
	if err != nil {
		return nil, err
	}
	seen := map[uint64]bool{}
	var targets []uint64
	for _, id := range req.GetMemberIds() {
		if id != 0 && !seen[id] {
			seen[id] = true
			targets = append(targets, id)
		}
	}
	if len(targets) == 0 {
		return nil, invalid("กรุณาเลือกสมาชิก")
	}
	if len(targets) > 1000 {
		return nil, invalid("เลือกได้ครั้งละไม่เกิน 1000 คน")
	}
	rates, err := ParseRates(req.GetRates())
	if err != nil {
		return nil, err
	}
	now := s.now()
	err = store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		// ทุกคนต้องอยู่ในสิทธิ์ ไม่งั้นไม่บันทึกใครเลย (ระบบเดิม canSetPayoutRate)
		args := []any{c.GetOwnerId()}
		for _, id := range targets {
			args = append(args, id)
		}
		q := `SELECT COUNT(*) FROM users WHERE owner_id = ? AND id IN (` + strings.Repeat(",?", len(targets))[1:] + `) AND role IN ('M','S') AND deleted_at IS NULL`
		if agent != 0 {
			q += ` AND parent_id = ?`
			args = append(args, agent)
		}
		var n int
		if err := tx.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
			return err
		}
		if n != len(targets) {
			return access.ErrDenied
		}
		for _, id := range targets {
			if err := SaveUserRates(ctx, tx, s.ids, c.GetOwnerId(), id, c.GetId(), rates, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, s.fail("mrates.save", err)
	}
	return &dbv1.SaveMemberRatesResponse{}, nil
}
