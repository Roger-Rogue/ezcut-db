package bets

import (
	"context"

	dbv1 "github.com/Roger-Rogue/ezcut-db/gen/ezcut/db/v1"
	"github.com/Roger-Rogue/ezcut-db/internal/money"
)

// RoundLimits เลขอั้น / เลขเต็ม / เฝ้าระวังของงวด รวมเลขที่ยอดรับครบเพดานแล้ว (หน้าสถานะหวย)
// ระบบเดิมเขียนเลขที่ยอดครบลง lottery_full ตอนบันทึก หน้าสถานะหวยจึงเห็นรวมกัน ที่นี่คิดจากยอดรวมตอนอ่าน
func RoundLimits(ctx context.Context, q Querier, ownerID, roundID uint64) ([]*dbv1.LimitGroup, error) {
	lim, rows, _, err := loadLimits(ctx, q, roundID)
	if err != nil {
		return nil, err
	}
	caps, err := loadCaps(ctx, q, ownerID)
	if err != nil {
		return nil, err
	}
	autoFull := map[Key]bool{}
	if len(caps) > 0 {
		used, err := q.QueryContext(ctx, `SELECT bet_type_id, number, accepted_amount + pending_amount FROM round_number_totals
			WHERE round_id = ? AND accepted_amount + pending_amount > 0`, roundID)
		if err != nil {
			return nil, err
		}
		defer used.Close()
		for used.Next() {
			var k Key
			var v string
			if err := used.Scan(&k.BetType, &k.Number, &v); err != nil {
				return nil, err
			}
			capC, ok := caps[k.BetType]
			if !ok {
				continue
			}
			c, err := money.Parse(v)
			if err != nil {
				return nil, err
			}
			if c >= capC && !lim.Closed[k] {
				autoFull[k] = true
			}
		}
		if err := used.Err(); err != nil {
			return nil, err
		}
	}
	return limitGroups(rows, autoFull), nil
}
