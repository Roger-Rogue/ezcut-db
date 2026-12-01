package summary

// สู้บน / สู้ล่าง พอร์ตจากระบบเดิม (AdminController::fight_top / fight_bot / calculatorTicketResult* / cutFightTickets /
// getFightTopCutOrder / cutFightBotTickets อ่านล่าสุด 1 ธ.ค. 2569) เทียบกับพอร์ตของหน้าบ้าน ezcut-frontend/src/lib/api/mock/fight.ts
// คิดเป็น float64 แบบระบบเดิม (เป็นตารางวิเคราะห์ ยอดตัดส่งออกมาเป็นจำนวนเต็มตามตัดเศษ)

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"sort"
	"strconv"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	dbv1 "github.com/Roger-Rogue/ezcut-db/gen/ezcut/db/v1"
	"github.com/Roger-Rogue/ezcut-db/internal/access"
	"github.com/Roger-Rogue/ezcut-db/internal/money"
	"github.com/Roger-Rogue/ezcut-db/internal/rounds"
)

type side int

const (
	top side = iota
	bottom
)

var (
	sideTypes = map[side][]uint8{top: {1, 2, 3, 4, 5, 6}, bottom: {7, 8}}
	// 3 ล่างนับในตารางสู้บนแต่ไม่ตัดส่ง
	cutTypes = map[side][]uint8{top: {1, 2, 3, 4, 5}, bottom: {7, 8}}
	sideSize = map[side]int{top: 1000, bottom: 100}
)

func contains(list []uint8, bt uint8) bool {
	for _, x := range list {
		if x == bt {
			return true
		}
	}
	return false
}

type fightEntry struct {
	bt       uint8
	number   string
	amount   float64 // ยอดแทง (ก่อนปรับเลขอั้น)
	discount float64 // ส่วนลด
	stake    float64 // ยอดเสี่ยงในหน่วยราคาตั้งสู้
}

type fightRate struct{ pay, discPct float64 }

type cutLine struct {
	bt     uint8
	number string
	amount float64
}

type fightResult struct {
	net              []float64
	betTotal, netTot float64
	cut              []cutLine
	hasEntries       bool
}

func pad(i, digits int) string {
	s := strconv.Itoa(i)
	for len(s) < digits {
		s = "0" + s
	}
	return s
}

func uniquePerms(s string) []string {
	if len(s) <= 1 {
		return []string{s}
	}
	seen := map[string]bool{}
	var out []string
	for i := 0; i < len(s); i++ {
		for _, rest := range uniquePerms(s[:i] + s[i+1:]) {
			p := s[i:i+1] + rest
			if !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	return out
}

// winIndexes เลขผล (index) ที่บรรทัดนี้ถูก
func winIndexes(sd side, bt uint8, number string) []int {
	if number == "" || strings.Trim(number, "0123456789") != "" {
		return nil
	}
	var out []int
	if sd == bottom {
		switch bt {
		case 7:
			n, _ := strconv.Atoi(number)
			return []int{n}
		case 8:
			for i := 0; i < 100; i++ {
				if strings.Contains(pad(i, 2), number) {
					out = append(out, i)
				}
			}
		}
		return out
	}
	switch bt {
	case 1, 6:
		n, _ := strconv.Atoi(number)
		return []int{n}
	case 2:
		for _, p := range uniquePerms(number) {
			n, _ := strconv.Atoi(p)
			out = append(out, n)
		}
	case 3:
		for h := 0; h < 10; h++ {
			n, _ := strconv.Atoi(strconv.Itoa(h) + number)
			out = append(out, n)
		}
	case 4:
		if len(number) != 2 {
			return nil
		}
		a, b := number[0], number[1]
		for i := 0; i < 1000; i++ {
			d := pad(i, 3)
			ca, cb := strings.Count(d, string(a)), strings.Count(d, string(b))
			if (a == b && ca >= 2) || (a != b && ca >= 1 && cb >= 1) {
				out = append(out, i)
			}
		}
	case 5:
		for i := 0; i < 1000; i++ {
			if strings.Contains(pad(i, 3), number) {
				out = append(out, i)
			}
		}
	}
	return out
}

// topCutOrder ลำดับประเภทที่ตัดของเลขที่เกิน (สู้บน) n = เลขท้าย 2 ตัวเดียวกันที่เกิน, m = เลขชุดโต๊ดเดียวกันที่เกิน
func topCutOrder(n, m int) []uint8 {
	pair := []uint8{2, 3}
	if n > m {
		pair = []uint8{3, 2}
	}
	count := map[uint8]int{3: n, 2: m}
	var out []uint8
	for _, bt := range pair {
		if count[bt] >= 5 {
			out = append(out, bt)
		}
	}
	out = append(out, 1)
	for _, bt := range pair {
		if count[bt] < 5 {
			out = append(out, bt)
		}
	}
	return append(out, 4, 5)
}

const overMin = 0.005

func computeFight(sd side, entries []fightEntry, rates map[uint8]fightRate, fight *float64, roundTo float64) fightResult {
	size := sideSize[sd]
	payout := make([]float64, size)
	var rows []fightEntry
	for _, e := range entries {
		keep := e.stake != 0
		if sd == bottom {
			keep = e.amount != 0 || e.stake != 0
		}
		if contains(sideTypes[sd], e.bt) && keep {
			rows = append(rows, e)
		}
	}
	var betTotal, discountAll float64
	idxOf := make([][]int, len(rows))
	for k, e := range rows {
		idxOf[k] = winIndexes(sd, e.bt, e.number)
		betTotal += e.amount
		discountAll += e.discount
		for _, i := range idxOf[k] {
			payout[i] += e.stake * rates[e.bt].pay
		}
	}
	netTotal := betTotal - discountAll
	cutPayout := make([]float64, size)
	cutAmount := map[int]float64{}

	if fight != nil && len(rows) > 0 {
		capV := *fight + netTotal
		r := roundTo
		if r <= 0 {
			r = 1
		}
		over := make([]float64, size)
		for i, p := range payout {
			if p != 0 {
				over[i] = p - capV
			}
		}
		isOver := func(i int) bool { return over[i] > overMin }
		hold := make([]float64, len(rows))
		covered := map[int]map[uint8][]int{}
		for k, e := range rows {
			if contains(cutTypes[sd], e.bt) && e.stake > 0 && rates[e.bt].pay > 0 {
				hold[k] = e.stake
			}
			if hold[k] <= 0 {
				continue
			}
			for _, i := range idxOf[k] {
				if covered[i] == nil {
					covered[i] = map[uint8][]int{}
				}
				covered[i][e.bt] = append(covered[i][e.bt], k)
			}
		}
		order := func(cell int) []int {
			by := covered[cell]
			if by == nil {
				return nil
			}
			var out []int
			if sd == top {
				n := 0
				for h := 0; h < 10; h++ {
					if isOver(h*100 + cell%100) {
						n++
					}
				}
				m := 0
				for _, i := range winIndexes(top, 2, pad(cell, 3)) {
					if isOver(i) {
						m++
					}
				}
				for _, bt := range topCutOrder(n, m) {
					out = append(out, by[bt]...)
				}
				return out
			}
			// วิ่งล่างที่ยังถือยอด เรียงตามจำนวนผลที่ยังเกินมากไปน้อย ถึง 14 ผลขึ้นไป → วิ่งล่างก่อน 2 ตัวล่าง
			type rc struct{ k, c int }
			var runs []rc
			for _, k := range by[8] {
				if hold[k] <= 0 {
					continue
				}
				c := 0
				for _, i := range idxOf[k] {
					if isOver(i) {
						c++
					}
				}
				runs = append(runs, rc{k, c})
			}
			sort.SliceStable(runs, func(i, j int) bool { return runs[i].c > runs[j].c })
			var runK []int
			for _, x := range runs {
				runK = append(runK, x.k)
			}
			if len(runs) > 0 && runs[0].c >= 14 {
				return append(runK, by[7]...)
			}
			return append(append(out, by[7]...), runK...)
		}
		var cutBuy, cutDiscount float64
		stuck := map[int]bool{}
		for {
			cell := -1
			for i := 0; i < size; i++ {
				if isOver(i) && !stuck[i] && (cell < 0 || over[i] < over[cell]) {
					cell = i
				}
			}
			if cell < 0 {
				break
			}
			best := -1
			for _, k := range order(cell) {
				if hold[k] > 0 {
					best = k
					break
				}
			}
			if best < 0 {
				stuck[cell] = true
				continue
			}
			rate := rates[rows[best].bt]
			step := math.Ceil(math.Round(over[cell]/rate.pay/r*1e6)/1e6) * r
			cut := math.Min(step, hold[best])
			if cut <= 0 {
				stuck[cell] = true
				continue
			}
			hold[best] -= cut
			cutAmount[best] += cut
			cutBuy += cut
			cutDiscount += cut * rate.discPct / 100
			for _, i := range idxOf[best] {
				over[i] -= cut * rate.pay
				cutPayout[i] += cut * rate.pay
			}
		}
		betTotal = math.Ceil(betTotal - cutBuy)
		netTotal -= math.Ceil(cutBuy - cutDiscount)
	}

	net := make([]float64, size)
	for i := range net {
		net[i] = netTotal - (payout[i] - cutPayout[i])
	}
	var cuts []cutLine
	for k, a := range cutAmount {
		cuts = append(cuts, cutLine{rows[k].bt, rows[k].number, a})
	}
	sort.SliceStable(cuts, func(i, j int) bool {
		if cuts[i].bt != cuts[j].bt {
			return cuts[i].bt < cuts[j].bt
		}
		return cuts[i].number < cuts[j].number
	})
	return fightResult{net: net, betTotal: betTotal, netTot: netTotal, cut: cuts, hasEntries: len(rows) > 0}
}

type analysis struct {
	winPct, losePct, winHigh, winAvg, winLow, loseHigh, loseAvg, loseLow, edgePct, edgeAmount float64
}

// analyse ป๊อปอัพวิเคราะห์บน/ล่าง (ระบบเดิม "ต่ำสุด เสีย" เป็น 0 เสมอเพราะไม่เคยอัปเดต ที่นี่คิดจริง)
func analyse(net []float64, netTotal float64) analysis {
	n := float64(len(net))
	var a analysis
	var posSum, negSum float64
	var posCount, negCount float64
	for _, v := range net {
		if v < 0 {
			negSum += v
			negCount++
			a.loseHigh = math.Min(a.loseHigh, v)
			if a.loseLow == 0 {
				a.loseLow = v
			} else {
				a.loseLow = math.Max(a.loseLow, v)
			}
			continue
		}
		posSum += v
		posCount++
		if v > 0 {
			a.winHigh = math.Max(a.winHigh, v)
			if a.winLow == 0 {
				a.winLow = v
			} else {
				a.winLow = math.Min(a.winLow, v)
			}
		}
	}
	base := posSum
	if base == 0 {
		base = 1
	}
	a.winPct, a.losePct = posCount/n*100, negCount/n*100
	a.winAvg, a.loseAvg = netTotal*(posCount/n), negSum/n
	a.edgePct, a.edgeAmount = (posSum+negSum)/base*100, (posSum+negSum)/n
	return a
}

// fmtF float → เงิน 2 ตำแหน่ง (ปัดครึ่งออกจากศูนย์)
func fmtF(v float64) string {
	return money.Format(int64(math.Round(v * 100)))
}

// ------------------------------------------------------------------ ยอดจากฐานข้อมูล

// fightRates ราคาตั้งสู้ = ชุดราคาปัจจุบันของบัญชีเจ้าของ (role O) หน้า lotto_fight_price
func (s *Service) fightRates(ctx context.Context, ownerID uint64) (map[uint8]fightRate, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT i.bet_type_id, i.pay_rate, i.discount_pct FROM users u JOIN rate_set_items i ON i.rate_set_id = u.current_rate_set_id
		WHERE u.owner_id = ? AND u.role = 'O' AND u.deleted_at IS NULL`, ownerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[uint8]fightRate{}
	for rows.Next() {
		var bt uint8
		var pay, disc float64
		if err := rows.Scan(&bt, &pay, &disc); err != nil {
			return nil, err
		}
		out[bt] = fightRate{pay, disc}
	}
	return out, rows.Err()
}

func typeList(types []uint8) string {
	parts := make([]string, len(types))
	for i, t := range types {
		parts[i] = strconv.Itoa(int(t))
	}
	return strings.Join(parts, ",")
}

// fightEntries ยอดต่อเลขของมุมมอง รวมเป็น (ประเภท, เลข) แบบ getFightRemaining / v_ticket_list_sumary ของระบบเดิม
func (s *Service) fightEntries(ctx context.Context, roundID uint64, view dbv1.SummaryView, sd side, rates map[uint8]fightRate) ([]fightEntry, error) {
	types := typeList(sideTypes[sd]) // ค่าคงที่ในโค้ด ไม่ใช่ค่าจากผู้ใช้
	type key struct {
		bt     uint8
		number string
	}
	agg := map[key]*fightEntry{}
	var order []key
	add := func(k key, amount, discount, stake float64) {
		e := agg[k]
		if e == nil {
			e = &fightEntry{bt: k.bt, number: k.number}
			agg[k] = e
			order = append(order, k)
		}
		e.amount += amount
		e.discount += discount
		e.stake += stake
	}
	if view == dbv1.SummaryView_SUMMARY_VIEW_OUT {
		rows, err := s.db.QueryContext(ctx, `SELECT l.bet_type_id, l.number, l.amount, IFNULL(l.discount_amount, 0)
			FROM betout_lines l JOIN betouts b ON b.id = l.betout_id
			WHERE b.round_id = ? AND b.status = 'sent' AND l.bet_type_id IN (`+types+`) ORDER BY l.bet_type_id, l.number, l.id`, roundID)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var k key
			var amt, disc float64
			if err := rows.Scan(&k.bt, &k.number, &amt, &disc); err != nil {
				return nil, err
			}
			add(k, amt, disc, amt)
		}
		return collect(agg, order), rows.Err()
	}

	// ยอดส่งแล้วต่อเลข (รับไว้เท่านั้น) ส่วนลดของยอดส่งคิดที่ % ส่วนลดของราคาตั้งสู้ ปัดรายบรรทัด 2 ตำแหน่ง (v_ticket_betout_list)
	sent := map[key][2]float64{}
	if view != dbv1.SummaryView_SUMMARY_VIEW_IN {
		rows, err := s.db.QueryContext(ctx, `SELECT l.bet_type_id, l.number, l.amount FROM betout_lines l JOIN betouts b ON b.id = l.betout_id
			WHERE b.round_id = ? AND b.status = 'sent' AND l.bet_type_id IN (`+types+`)`, roundID)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var k key
			var amt float64
			if err := rows.Scan(&k.bt, &k.number, &amt); err != nil {
				rows.Close()
				return nil, err
			}
			v := sent[k]
			v[0] += amt
			v[1] += math.Round(amt*rates[k.bt].discPct/100*100) / 100
			sent[k] = v
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	rows, err := s.db.QueryContext(ctx, `SELECT bet_type_id, number, amount_effective, discount_amount, is_reduced, IFNULL(reduced_mode, ''),
			IFNULL(reduced_pay_pct, 50), pay_rate
		FROM ticket_lines WHERE round_id = ? AND status IN ('accepted','edited') AND bet_type_id IN (`+types+`)
		ORDER BY bet_type_id, number, amount DESC, id`, roundID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	first := map[key]bool{}
	for rows.Next() {
		var (
			k            key
			eff, disc    float64
			reduced      bool
			mode         string
			pct, linePay float64
		)
		if err := rows.Scan(&k.bt, &k.number, &eff, &disc, &reduced, &mode, &pct, &linePay); err != nil {
			return nil, err
		}
		// บรรทัดแรก (ยอดตอนแทงมากสุด บันทึกก่อน) ของเลขรับยอดส่งแล้วทั้งก้อน เหมือนระบบเดิม
		if v, ok := sent[k]; ok && !first[k] {
			eff -= v[0]
			disc -= v[1]
		}
		first[k] = true
		factor := 1.0
		if reduced {
			if mode == "baht" && rates[k.bt].pay > 0 {
				factor = linePay / rates[k.bt].pay
			} else if mode != "baht" {
				factor = pct / 100
			}
		}
		add(k, eff, disc, eff*factor)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// เลขที่มีแค่แทงออก (ไม่มีบรรทัดรับแล้ว)
	for k, v := range sent {
		if !first[k] {
			add(k, -v[0], -v[1], -v[0])
		}
	}
	return collect(agg, order), nil
}

func collect[K comparable](agg map[K]*fightEntry, order []K) []fightEntry {
	out := make([]fightEntry, 0, len(order))
	for _, k := range order {
		out = append(out, *agg[k])
	}
	return out
}

// GetFightGrid สู้บน / สู้ล่าง
func (s *Service) GetFightGrid(ctx context.Context, req *dbv1.GetFightGridRequest) (*dbv1.GetFightGridResponse, error) {
	c := req.GetCaller()
	var sd side
	perm := "fight_top"
	switch req.GetSide() {
	case dbv1.FightSide_FIGHT_SIDE_TOP:
	case dbv1.FightSide_FIGHT_SIDE_BOTTOM:
		sd, perm = bottom, "fight_bot"
	default:
		return nil, status.Error(codes.InvalidArgument, "ไม่ระบุสู้บนหรือสู้ล่าง")
	}
	if err := access.Admin(c, perm); err != nil {
		return nil, err
	}
	var fight *float64
	if f := strings.TrimSpace(req.GetFight()); f != "" {
		v, err := strconv.ParseFloat(f, 64)
		if err != nil || v < 0 || math.IsInf(v, 0) || math.IsNaN(v) {
			return nil, status.Error(codes.InvalidArgument, "ตั้งสู้ไม่ถูกต้อง")
		}
		fight = &v
	}
	roundTo := float64(req.GetRoundTo())
	if roundTo == 0 {
		roundTo = 1
	}
	r, err := rounds.LoadView(ctx, s.db, c.GetOwnerId(), req.GetRoundId(), s.now())
	if err != nil {
		return nil, s.fail("fight.round", err)
	}
	rates, err := s.fightRates(ctx, c.GetOwnerId())
	if err != nil {
		return nil, s.fail("fight.rates", err)
	}
	view := req.GetView()
	if view == dbv1.SummaryView_SUMMARY_VIEW_UNSPECIFIED {
		view = dbv1.SummaryView_SUMMARY_VIEW_KEPT
	}
	entries, err := s.fightEntries(ctx, r.ID, view, sd, rates)
	if err != nil {
		return nil, s.fail("fight.entries", err)
	}
	res := computeFight(sd, entries, rates, fight, roundTo)
	digits := 3
	if sd == bottom {
		digits = 2
	}
	idx := make([]int, len(res.net))
	for i := range idx {
		idx[i] = i
	}
	if req.GetSortByNet() {
		sort.SliceStable(idx, func(a, b int) bool { return res.net[idx[a]] < res.net[idx[b]] })
	}
	out := &dbv1.GetFightGridResponse{BetTotal: fmtF(res.betTotal), NetTotal: fmtF(res.netTot)}
	for _, i := range idx {
		out.Results = append(out.Results, &dbv1.FightCell{Number: pad(i, digits), Net: fmtF(res.net[i])})
	}
	var first3, last2 string
	err = s.db.QueryRowContext(ctx, `SELECT first3, last2 FROM round_results WHERE round_id = ?`, r.ID).Scan(&first3, &last2)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return nil, s.fail("fight.prize", err)
	case sd == top:
		out.Prize = []string{first3}
	default:
		out.Prize = []string{last2}
	}
	if res.hasEntries {
		a := analyse(res.net, res.netTot)
		out.Analysis = &dbv1.FightAnalysis{WinPct: fmtF(a.winPct), LosePct: fmtF(a.losePct), WinHigh: fmtF(a.winHigh), WinAvg: fmtF(a.winAvg),
			WinLow: fmtF(a.winLow), LoseHigh: fmtF(a.loseHigh), LoseAvg: fmtF(a.loseAvg), LoseLow: fmtF(a.loseLow), EdgePct: fmtF(a.edgePct),
			EdgeAmount: fmtF(a.edgeAmount)}
	}
	if fight != nil {
		// ยอดตัดส่ง 100% ปัดขึ้นตามตัดเศษ (เหมือนฟอร์มแทงออกของหน้าสู้ในระบบเดิม)
		g := &dbv1.CutGroup{Pct: 100}
		for _, l := range res.cut {
			amt := int64(math.Ceil(l.amount/roundTo) * roundTo)
			if amt > 0 {
				g.Lines = append(g.Lines, &dbv1.BetoutLineInput{BetType: uint32(l.bt), Number: l.number, Amount: amt})
			}
		}
		out.Cut = []*dbv1.CutGroup{g}
	}
	return out, nil
}
