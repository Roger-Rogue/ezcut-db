// Package money เงินและเปอร์เซ็นต์เป็นจำนวนเต็มหน่วยสตางค์ (DECIMAL(x,2) ใน DB) ไม่ใช้ float
//
// ปัดเศษแบบ ROUND ของ MySQL กับ DECIMAL: ครึ่งหนึ่งปัดออกจากศูนย์ (สูตรของระบบเดิมใช้ ROUND(..., 2))
package money

import (
	"errors"
	"math"
	"math/big"
	"strconv"
	"strings"
)

// Cents จำนวนเงิน (หรือเปอร์เซ็นต์) คูณ 100
type Cents = int64

// ErrOverflow ผลคูณใหญ่เกินเก็บได้
var ErrOverflow = errors.New("จำนวนเงินใหญ่เกินไป")

// Parse "123.45" / "-0.5" / "100" → สตางค์ (ทศนิยมไม่เกิน 2 ตำแหน่ง)
func Parse(s string) (Cents, error) {
	s = strings.TrimSpace(s)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	whole, frac, _ := strings.Cut(s, ".")
	if whole == "" || len(frac) > 2 {
		return 0, errors.New("รูปแบบเงินไม่ถูกต้อง: " + s)
	}
	frac += strings.Repeat("0", 2-len(frac))
	w, err := strconv.ParseInt(whole, 10, 64)
	if err != nil || w > math.MaxInt64/100-1 {
		return 0, errors.New("รูปแบบเงินไม่ถูกต้อง: " + s)
	}
	f, err := strconv.ParseInt(frac, 10, 64)
	if err != nil {
		return 0, errors.New("รูปแบบเงินไม่ถูกต้อง: " + s)
	}
	c := w*100 + f
	if neg {
		c = -c
	}
	return c, nil
}

// Format สตางค์ → "123.45"
func Format(c Cents) string {
	sign := ""
	if c < 0 {
		sign = "-"
		c = -c
	}
	return sign + strconv.FormatInt(c/100, 10) + "." + leftPad(strconv.FormatInt(c%100, 10))
}

func leftPad(s string) string {
	if len(s) == 1 {
		return "0" + s
	}
	return s
}

// Baht บาทเต็ม → สตางค์
func Baht(b int64) (Cents, error) {
	if b > math.MaxInt64/100 || b < math.MinInt64/100 {
		return 0, ErrOverflow
	}
	return b * 100, nil
}

// MulDivRound ปัดเศษของ a*b/d (d > 0) แบบครึ่งหนึ่งออกจากศูนย์ คำนวณด้วย big.Int ไม่ล้น
func MulDivRound(a, b, d int64) (int64, error) {
	if d <= 0 {
		return 0, errors.New("ตัวหารต้องมากกว่า 0")
	}
	p := new(big.Int).Mul(big.NewInt(a), big.NewInt(b))
	neg := p.Sign() < 0
	p.Abs(p)
	q, r := new(big.Int).QuoRem(p, big.NewInt(d), new(big.Int))
	if new(big.Int).Mul(r, big.NewInt(2)).Cmp(big.NewInt(d)) >= 0 {
		q.Add(q, big.NewInt(1))
	}
	if neg {
		q.Neg(q)
	}
	if !q.IsInt64() {
		return 0, ErrOverflow
	}
	return q.Int64(), nil
}

// Percent สตางค์ × เปอร์เซ็นต์ (เก็บเป็นสตางค์ เช่น 28.00% = 2800) ปัดเป็นสตางค์ = ROUND(x * pct / 100, 2)
func Percent(c Cents, pct Cents) (Cents, error) {
	return MulDivRound(c, pct, 10000)
}

// Times สตางค์ × บาทเต็ม (ราคาจ่าย × ยอดแทง) ไม่ต้องปัด
func Times(c Cents, n int64) (Cents, error) {
	return MulDivRound(c, n, 1)
}
