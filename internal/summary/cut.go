package summary

import (
	"context"
	"sort"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	dbv1 "github.com/Roger-Rogue/ezcut-db/gen/ezcut/db/v1"
	"github.com/Roger-Rogue/ezcut-db/internal/access"
	"github.com/Roger-Rogue/ezcut-db/internal/money"
	"github.com/Roger-Rogue/ezcut-db/internal/rounds"
)

// PermCut สิทธิ์พนักงานของหน้าตัดเลข (menus.code betout_cut)
const PermCut = "betout_cut"

// cutAmount ยอดตัดของกลุ่ม (สตางค์ ลงตัวตัดเศษ) = ปัดขึ้น(remain × pct/100 ÷ roundTo) × roundTo, remain ≤ 0 = 0
func cutAmount(remain money.Cents, pct, roundTo int64) money.Cents {
	unit := roundTo * 100
	x := remain * pct // หน่วย สตางค์ × %
	div := 100 * unit
	if x <= 0 {
		return 0
	}
	return (x + div - 1) / div * unit
}

type numAmount struct {
	number string
	amount money.Cents
}

func sortEntries(list []numAmount, order dbv1.SummarySort) {
	if order == dbv1.SummarySort_SUMMARY_SORT_NUMBER {
		sort.Slice(list, func(i, j int) bool { return list[i].number < list[j].number })
		return
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].amount != list[j].amount {
			return list[i].amount > list[j].amount
		}
		return list[i].number < list[j].number
	})
}

// GetCutPlan ตัดเลข
func (s *Service) GetCutPlan(ctx context.Context, req *dbv1.GetCutPlanRequest) (*dbv1.GetCutPlanResponse, error) {
	c := req.GetCaller()
	if err := access.Admin(c, PermCut); err != nil {
		return nil, err
	}
	roundTo := int64(req.GetRoundTo())
	if roundTo == 0 {
		roundTo = 1
	}
	if roundTo > 100_000 {
		return nil, status.Error(codes.InvalidArgument, "ตัดเศษไม่ถูกต้อง")
	}
	var splits []int64
	var sum int64
	for _, p := range req.GetSplits() {
		if p == 0 || p > 100 {
			return nil, status.Error(codes.InvalidArgument, "เปอร์เซ็นต์ต้องอยู่ระหว่าง 1 ถึง 100")
		}
		splits = append(splits, int64(p))
		sum += int64(p)
	}
	if sum > 100 {
		return nil, status.Error(codes.InvalidArgument, "เปอร์เซ็นต์รวมต้องไม่เกิน 100")
	}
	if len(splits) == 0 {
		splits = []int64{100}
	}
	keep := map[uint8]money.Cents{}
	for bt, v := range req.GetKeep() {
		if bt < 1 || bt > betTypes || strings.TrimSpace(v) == "" {
			continue
		}
		k, err := money.Parse(v)
		if err != nil || k < 0 {
			return nil, status.Error(codes.InvalidArgument, "ยอดเก็บไม่ถูกต้อง")
		}
		keep[uint8(bt)] = k
	}
	r, err := rounds.LoadActive(ctx, s.db, c.GetOwnerId(), s.now())
	if err != nil {
		return nil, s.fail("cut.round", err)
	}
	sums, err := s.sums(ctx, r.ID, req.GetView(), 0)
	if err != nil {
		return nil, s.fail("cut.sums", err)
	}
	byType := make([][]numAmount, betTypes+1)
	for k, v := range sums {
		if k.bt >= 1 && k.bt <= betTypes {
			byType[k.bt] = append(byType[k.bt], numAmount{k.number, v.amount})
		}
	}
	res := &dbv1.GetCutPlanResponse{}
	groups := make([]*dbv1.CutGroup, len(splits))
	for i, p := range splits {
		groups[i] = &dbv1.CutGroup{Pct: uint32(p)}
	}
	var total money.Cents
	for bt := uint8(1); bt <= betTypes; bt++ {
		list := byType[bt]
		sortEntries(list, req.GetSort())
		k, cut := keep[bt]
		left := make([]numAmount, len(list))
		for i, e := range list {
			left[i] = e
			if !cut {
				continue
			}
			for g, p := range splits {
				amt := cutAmount(e.amount-k, p, roundTo)
				if amt <= 0 {
					continue
				}
				groups[g].Lines = append(groups[g].Lines, &dbv1.BetoutLineInput{BetType: uint32(bt), Number: e.number, Amount: amt / 100})
				left[i].amount -= amt
			}
		}
		// แถวคงลำดับเดิม (ระบบเดิมแสดงยอดคงเหลือตามลำดับของยอดก่อนตัด)
		col := &dbv1.NumberColumn{BetType: uint32(bt)}
		var colTotal money.Cents
		for _, e := range left {
			col.Entries = append(col.Entries, &dbv1.NumberAmount{Number: e.number, Amount: money.Format(e.amount)})
			colTotal += e.amount
		}
		col.Total = money.Format(colTotal)
		total += colTotal
		res.Columns = append(res.Columns, col)
	}
	res.Total, res.Groups = money.Format(total), groups
	return res, nil
}
