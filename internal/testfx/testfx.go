// Package testfx ข้อมูลตั้งต้นของเทสต์ที่ใช้ร่วมกันหลายแพ็กเกจ (ข้อมูลสมมุติทั้งหมด ใช้กับฐานข้อมูลจาก testdb เท่านั้น)
//
// เว็บ demo (owner 10) งวด 77001 วันที่ 2026-12-16 ปิดรับ 15:00 สถานะเปิดรับ
//
//	1001 เจ้าของ, 1002 พนักงาน (สิทธิ์ home, ticket_add_dealer), 1003 พนักงาน (home)
//	2001 เอเย่นต์ ส่วนลด 30%, 2002 รับอัตโนมัติ ส่วนลด 28%, 2003 ไม่มีราคา, 3001 สมาชิกย่อยของ 2001 ส่วนลด 25%
//	เลขอั้น 3 บน 123 จ่าย 50%, 2 บน 99 จ่าย 45 บาท, เลขเต็ม 2 ล่าง 00, เฝ้าระวัง 2 บน 13
//	เพดาน 3 บน 5,000 / 2 บน 1,000 ต่อเลข
package testfx

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	ezcutdb "github.com/Roger-Rogue/ezcut-db"
	"github.com/Roger-Rogue/ezcut-db/internal/store"
	"github.com/Roger-Rogue/ezcut-db/internal/testdb"
)

// Close เวลาปิดรับของงวดทดสอบ
var Close = time.Date(2026, 12, 16, 15, 0, 0, 0, store.Bangkok)

// RoundID งวดทดสอบ
const RoundID = 77001

// New ฐานข้อมูลทดสอบที่ migrate แล้วและใส่ข้อมูลตั้งต้น
func New(t testing.TB) *sql.DB {
	t.Helper()
	db := testdb.New(t)
	r, _ := ezcutdb.NewRunner(db, nil)
	if _, err := r.Up(context.Background()); err != nil {
		t.Fatal(err)
	}
	Seed(t, db)
	return db
}

// Seed ใส่ข้อมูลตั้งต้นลงฐานข้อมูลที่ migrate แล้ว
func Seed(t testing.TB, db *sql.DB) {
	t.Helper()
	testdb.Exec(t, db,
		`INSERT INTO sites (id, code, name, created_at) VALUES (1, 'main', 'เว็บหลัก', NOW(3))`,
		`INSERT INTO owners (id, site_id, code, name, created_at) VALUES (10, 1, 'demo', 'ทดสอบ', NOW(3))`,
		`INSERT INTO menus (code, name, group_name, for_role, sort_order) VALUES ('home', 'หน้าหลัก', '', 'A', 1), ('ticket_add_dealer', 'แทงโพย', '', 'A', 2)`,
		`INSERT INTO users (id, owner_id, role, code, name, created_at) VALUES
		  (1001, 10, 'O', 'demo', 'เจ้าของ', NOW(3)), (1002, 10, 'A', 'A001', 'พนักงาน', NOW(3)), (1003, 10, 'A', 'A002', 'พนักงาน', NOW(3)),
		  (2001, 10, 'M', 'M001', 'เอเย่นต์', NOW(3)), (2003, 10, 'M', 'M003', 'ไม่มีราคา', NOW(3))`,
		`INSERT INTO users (id, owner_id, role, code, name, auto_accept, created_at) VALUES (2002, 10, 'M', 'M002', 'รับอัตโนมัติ', 1, NOW(3))`,
		`INSERT INTO users (id, owner_id, role, code, name, parent_id, created_at) VALUES (3001, 10, 'S', 'S00101', 'สมาชิกย่อย', 2001, NOW(3))`,
		`INSERT INTO staff_permissions (user_id, menu_code, created_at) VALUES (1002, 'home', NOW(3)), (1002, 'ticket_add_dealer', NOW(3)), (1003, 'home', NOW(3))`,
		`INSERT INTO rate_sets (id, owner_id, user_id, created_at) VALUES (501, 10, 2001, NOW(3)), (502, 10, 2002, NOW(3)), (503, 10, 3001, NOW(3))`,
		`UPDATE users SET current_rate_set_id = id - 1500 WHERE id IN (2001, 2002)`,
		`UPDATE users SET current_rate_set_id = 503 WHERE id = 3001`,
		`INSERT INTO rounds (id, owner_id, period_date, close_at, status, created_at) VALUES (77001, 10, '2026-12-16', '2026-12-16 15:00:00', 'open', NOW(3))`,
		`UPDATE owners SET current_round_id = 77001 WHERE id = 10`,
		`INSERT INTO round_number_limits (round_id, bet_type_id, number, kind, pay_pct, pay_rate, created_at) VALUES
		  (77001, 1, '123', 'reduced', 50, NULL, NOW(3)), (77001, 3, '99', 'reduced', NULL, 45, NOW(3)),
		  (77001, 7, '00', 'closed', NULL, NULL, NOW(3)), (77001, 3, '13', 'watch', NULL, NULL, NOW(3))`,
		`INSERT INTO owner_bet_caps (owner_id, bet_type_id, max_per_number) VALUES (10, 1, 5000), (10, 3, 1000)`,
	)
	pays := map[int]string{1: "900", 2: "150", 3: "90", 4: "12", 5: "3.20", 6: "150", 7: "90", 8: "4.20", 9: "450", 10: "450"}
	for set, disc := range map[int]string{501: "30", 502: "28", 503: "25"} {
		for bt, pay := range pays {
			testdb.Exec(t, db, fmt.Sprintf(`INSERT INTO rate_set_items (rate_set_id, bet_type_id, pay_rate, discount_pct) VALUES (%d, %d, %s, %s)`, set, bt, pay, disc))
		}
	}
}

// CheckTotals ยอดรวมต้องตรงกับบรรทัดโพยทุกแถว (กฎ: ทุกจุดที่เปลี่ยนโพยต้องปรับยอดรวมใน transaction เดียวกัน)
func CheckTotals(t testing.TB, db *sql.DB) {
	t.Helper()
	checks := map[string]string{
		"round_number_totals ไม่ตรงกับบรรทัดโพย": `SELECT COUNT(*) FROM round_number_totals n
			LEFT JOIN (SELECT round_id, bet_type_id, number,
				SUM(IF(status IN ('accepted','edited'), amount_effective, 0)) acc,
				SUM(IF(status = 'pending', amount_effective, 0)) pend,
				SUM(IF(status IN ('accepted','edited') AND is_reduced = 1, amount_effective, 0)) red
				FROM ticket_lines GROUP BY round_id, bet_type_id, number) l USING (round_id, bet_type_id, number)
			WHERE n.accepted_amount <> IFNULL(l.acc, 0) OR n.pending_amount <> IFNULL(l.pend, 0) OR n.reduced_amount <> IFNULL(l.red, 0)`,
		"round_member_totals ไม่ตรงกับบรรทัดโพย": `SELECT COUNT(*) FROM
			(SELECT round_id, user_id, bet_type_id, SUM(amount_effective) amt, SUM(discount_amount) disc, SUM(IFNULL(parent_discount_amount, 0)) pdisc
			 FROM ticket_lines WHERE status IN ('accepted','edited') GROUP BY round_id, user_id, bet_type_id) l
			LEFT JOIN round_member_totals m USING (round_id, user_id, bet_type_id)
			WHERE m.amount IS NULL OR m.amount <> l.amt OR m.discount_amount <> l.disc OR m.parent_discount_amount <> l.pdisc`,
		"หัวโพยไม่ตรงกับบรรทัด": `SELECT COUNT(*) FROM tickets t
			JOIN (SELECT ticket_id, SUM(amount_effective) eff FROM ticket_lines GROUP BY ticket_id) l ON l.ticket_id = t.id
			WHERE t.total_effective <> l.eff`,
		"สถานะบรรทัดไม่ตรงกับโพย": `SELECT COUNT(*) FROM ticket_lines l JOIN tickets t ON t.id = l.ticket_id WHERE l.status <> t.status`,
		"sent_amount ไม่ตรงกับแทงออกที่ส่งแล้ว": `SELECT COUNT(*) FROM round_number_totals n
			LEFT JOIN (SELECT l.round_id, l.bet_type_id, l.number, SUM(l.amount) sent FROM betout_lines l JOIN betouts b ON b.id = l.betout_id
				WHERE b.status = 'sent' GROUP BY l.round_id, l.bet_type_id, l.number) x USING (round_id, bet_type_id, number)
			WHERE n.sent_amount <> IFNULL(x.sent, 0)`,
	}
	for name, q := range checks {
		var n int
		if err := db.QueryRow(q).Scan(&n); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if n != 0 {
			t.Errorf("%s %d แถว", name, n)
		}
	}
}
