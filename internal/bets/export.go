package bets

import "context"

// ตัวช่วยยอดรวมต่อเลขให้บริการอื่น (แทงออก) ใช้ลำดับล็อกเดียวกับการบันทึกโพย ไม่เกิด deadlock

// SortKeys เลขไม่ซ้ำเรียงตามคีย์ของ round_number_totals
func SortKeys(keys []Key) []Key {
	lines := make([]Line, len(keys))
	for i, k := range keys {
		lines[i] = Line{Key: k}
	}
	return sortedKeys(lines)
}

// Normalize เลขโต๊ดเรียงหลัก ประเภทอื่นคืนตามเดิม
func Normalize(bt uint8, n string) string { return normalize(bt, n) }

// EnsureTotals สร้างแถวยอดรวมที่ยังไม่มี (เรียกก่อนเปิด transaction ที่จะล็อก) keys ต้องผ่าน SortKeys
func EnsureTotals(ctx context.Context, q Querier, roundID uint64, keys []Key) error {
	return insertTotals(ctx, q, roundID, keys)
}

// LockTotals ล็อกแถวยอดรวม (FOR UPDATE) ตามลำดับคีย์ แถวที่หายสร้างใหม่แล้วล็อกอีกรอบ
func LockTotals(ctx context.Context, q Querier, roundID uint64, keys []Key) error {
	used, err := loadUsed(ctx, q, roundID, keys, true)
	if err != nil || len(used) == len(keys) {
		return err
	}
	if err := insertTotals(ctx, q, roundID, keys); err != nil {
		return err
	}
	_, err = loadUsed(ctx, q, roundID, keys, true)
	return err
}
