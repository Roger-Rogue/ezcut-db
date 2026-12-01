// Package bets หน้าแทงโพย (ezcut.db.v1.BetService)
//
// กติกาตามระบบเดิม (ApiController::saveTicket / saveTicketUser / calculateTicket / checkLotteryFull /
// checkLotteryPriceFull / cancelTicketList, LotteryFullPay, procedure refreshTicketLineFacts อ่านล่าสุด 29 พ.ย. 2569 commit 0675e12)
//
//   - เลขเต็ม (เจ้าของตั้ง หรือยอดรับของเลขนั้นครบเพดานแล้ว) ไม่รับ ยกเว้นเจ้าของ/พนักงานเมื่อเปิด "พนักงานแทงเลขเต็มได้"
//   - เพดานยอดรับต่อเลข (owner_bet_caps) เช็กเฉพาะตอนสมาชิก/สมาชิกย่อยแทงเอง เจ้าของ/พนักงานแทงให้ไม่เช็ก
//     รายการที่เกินไม่รับทั้งรายการ (ไม่รับบางส่วน)
//   - เลขอั้น รับแต่จ่ายลด: แบบ % = ราคาจ่ายของแต่ละคน × %, แบบบาท = ราคาบาทนั้นเท่ากันทุกคน (รวมราคาเอเย่นต์)
//   - ส่วนลด = ROUND(ยอด × %ส่วนลด / 100, 2), ยอดจ่ายถ้าถูก = ROUND(ราคาจ่าย × ยอด, 2) (เลขอั้น % คูณ % แล้วปัดอีกชั้น)
//   - สมาชิกย่อย: คิดค่าชุดเดียวกันอีกชุดด้วยราคาเอเย่นต์ (parent_*) ใช้ในหน้าของเจ้าของและใบสรุปของเอเย่นต์
//
// ต่างจากระบบเดิม (แก้บั๊ก): รายการที่รับไม่ได้แสดงให้ผู้ใช้เห็นและต้องเลือกเองว่าจะตัดออก (เดิมตัดทิ้งเงียบ ๆ),
// เช็กยอดรับใน transaction เดียวกับการบันทึกพร้อมล็อกแถวยอดรวม (เดิมบันทึกพร้อมกันแล้วรับเกินเพดานได้)
package bets

import (
	"fmt"

	"github.com/Roger-Rogue/ezcut-db/internal/money"
)

// ชื่อประเภทแทง (bet_types.id 1-10) ใช้ในข้อความแจ้งผู้ใช้
var typeName = [...]string{"", "3 ตัวบน", "3 โต๊ด", "2 ตัวบน", "2 โต๊ด", "วิ่งบน", "3 ตัวล่าง", "2 ตัวล่าง", "วิ่งล่าง", "3 ตัวหน้า", "3 ตัวท้าย"}

// จำนวนหลักของแต่ละประเภท
var digits = [...]int{0, 3, 3, 2, 2, 1, 3, 2, 1, 3, 3}

func isTod(bt uint8) bool { return bt == 2 || bt == 4 }

// Key ประเภท + เลข (เลขโต๊ดเรียงหลักแล้ว)
type Key struct {
	BetType uint8
	Number  string
}

func (k Key) String() string { return fmt.Sprintf("%d:%s", k.BetType, k.Number) }

// Line รายการแทงที่ตรวจรูปแบบแล้ว
type Line struct {
	Row    uint32
	Key    Key
	Amount int64 // บาทเต็ม
}

// Reduced เลขอั้น 1 เลข
type Reduced struct {
	Pct   money.Cents // แบบ % (5000 = 50%) ใช้เมื่อ Fixed = false
	Price money.Cents // แบบบาท
	Fixed bool
}

// Note ข้อความต่อท้าย เช่น "เลขอั้น จ่าย 50%"
func (r Reduced) Note() string {
	if r.Fixed {
		return "เลขอั้น จ่าย " + trimZero(money.Format(r.Price)) + " บาท"
	}
	return "เลขอั้น จ่าย " + trimZero(money.Format(r.Pct)) + "%"
}

func trimZero(s string) string {
	for len(s) > 0 && (s[len(s)-1] == '0') {
		s = s[:len(s)-1]
	}
	return trimDot(s)
}

func trimDot(s string) string {
	if len(s) > 0 && s[len(s)-1] == '.' {
		return s[:len(s)-1]
	}
	return s
}

// Limits เลขอั้น / เลขเต็ม / เลขเฝ้าระวัง ของงวด
type Limits struct {
	Reduced map[Key]Reduced
	Closed  map[Key]bool
	Watch   map[Key]bool
}

// State สิ่งที่ใช้ตัดสินนอกจากรายการ
type State struct {
	// Used ยอดที่รับไว้แล้วต่อเลข (รับแล้ว + รอยืนยัน) เป็นสตางค์
	Used map[Key]money.Cents
	// Caps เพดานต่อเลขของแต่ละประเภท (ไม่มี = ไม่จำกัด)
	Caps map[uint8]money.Cents
	// CheckCaps สมาชิก/สมาชิกย่อยแทงเอง
	CheckCaps bool
	// BetClosed เจ้าของ/พนักงานแทงเลขเต็มได้ (owner_settings.staff_can_bet_closed)
	BetClosed bool
}

// Flag ผลของรายการ
type Flag uint8

const (
	FlagNone Flag = iota
	FlagReduced
	FlagFull
	FlagOverCap
)

// Rejected รับไม่ได้
func (f Flag) Rejected() bool { return f == FlagFull || f == FlagOverCap }

// Eval ผลตัดสินของรายการ 1 รายการ
type Eval struct {
	Line
	Flag    Flag
	Note    string
	Reduced *Reduced
}

// Evaluate ตัดสินรายการตามลำดับ (รายการที่รับได้นับเข้ายอดรับของรายการถัดไปในโพยเดียวกัน)
func Evaluate(lines []Line, lim Limits, st State) []Eval {
	used := make(map[Key]money.Cents, len(lines))
	for k, v := range st.Used {
		used[k] = v
	}
	out := make([]Eval, len(lines))
	for i, l := range lines {
		e := Eval{Line: l}
		capC, hasCap := st.Caps[l.Key.BetType]
		amount := l.Amount * 100
		closed := lim.Closed[l.Key] || (hasCap && used[l.Key] >= capC)
		switch {
		case closed && !st.BetClosed:
			e.Flag, e.Note = FlagFull, "เลขเต็ม ไม่รับ"
		case st.CheckCaps && hasCap && used[l.Key]+amount > capC:
			left := capC - used[l.Key]
			e.Flag = FlagOverCap
			if left > 0 {
				e.Note = fmt.Sprintf("เลข %s ของ %s รับเพิ่มได้ไม่เกิน %s บาท", l.Key.Number, typeName[l.Key.BetType], trimZero(money.Format(left)))
			} else {
				e.Note = fmt.Sprintf("ยอดแทง %s ของเลข %s เต็มแล้ว", typeName[l.Key.BetType], l.Key.Number)
			}
		default:
			used[l.Key] += amount
			if r, ok := lim.Reduced[l.Key]; ok {
				r := r
				e.Flag, e.Note, e.Reduced = FlagReduced, r.Note(), &r
			}
		}
		out[i] = e
	}
	return out
}

// Rate ราคาจ่ายและส่วนลดของประเภทหนึ่ง
type Rate struct {
	Pay      money.Cents
	Discount money.Cents // เปอร์เซ็นต์ × 100
}

// Values ค่าเงินของบรรทัดที่เก็บลง ticket_lines
type Values struct {
	PayRate  money.Cents // ราคาจ่ายที่เก็บ: ปกติ หรือราคาบาทของเลขอั้นแบบบาท
	Discount money.Cents // %ส่วนลด
	DiscAmt  money.Cents
	Payout   money.Cents // ยอดจ่ายถ้าถูก
}

// ขอบเขตของคอลัมน์ใน DB (DECIMAL(12,2) / DECIMAL(14,2))
const (
	maxAmountBaht = 9_999_999_999
	maxCents14    = 99_999_999_999_999
)

// Compute ค่าเงินของบรรทัดตามราคา (และเลขอั้นถ้ามี)
func Compute(amount int64, rate Rate, red *Reduced) (Values, error) {
	if amount < 0 || amount > maxAmountBaht {
		return Values{}, money.ErrOverflow
	}
	amountC, _ := money.Baht(amount)
	v := Values{PayRate: rate.Pay, Discount: rate.Discount}
	var err error
	if v.DiscAmt, err = money.Percent(amountC, rate.Discount); err != nil {
		return v, err
	}
	pay := rate.Pay
	if red != nil && red.Fixed {
		pay, v.PayRate = red.Price, red.Price
	}
	if v.Payout, err = money.Times(pay, amount); err != nil {
		return v, err
	}
	if red != nil && !red.Fixed {
		if v.Payout, err = money.Percent(v.Payout, red.Pct); err != nil {
			return v, err
		}
	}
	if v.Payout > maxCents14 || v.DiscAmt > maxCents14 {
		return v, money.ErrOverflow
	}
	return v, nil
}

// EffectivePay ราคาจ่ายที่ใช้จริงต่อบาท (แสดงในรายการที่แทงแล้ว)
func EffectivePay(payRate money.Cents, red *Reduced) money.Cents {
	if red != nil && !red.Fixed {
		p, _ := money.Percent(payRate, red.Pct)
		return p
	}
	return payRate
}
