// Package devseed สร้างฐานข้อมูลสำหรับทดสอบทั้งสาย (browser → core → ezcut-db) ด้วยข้อมูลสมมุติเท่านั้น
//
// ลบแล้วสร้างฐานข้อมูลใหม่ทุกครั้ง จึงยอมทำเฉพาะฐานข้อมูลที่ชื่อลงท้าย _test (กันเผลอชี้ไปฐานข้อมูลจริง)
// รหัสทดสอบเหมือน mock ของหน้าเว็บ: เว็บ demo / demo, A001, M001, M002, S00101 และ master MASTER รหัสผ่าน 1234 ทุกคน
package devseed

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"

	"github.com/go-sql-driver/mysql"

	ezcutdb "github.com/Roger-Rogue/ezcut-db"
	"github.com/Roger-Rogue/ezcut-db/internal/roles"
	"github.com/Roger-Rogue/ezcut-db/internal/secret"
	"github.com/Roger-Rogue/ezcut-db/internal/store"
)

var safeName = regexp.MustCompile(`^[a-z0-9_]+_test$`)

// Password รหัสผ่านของทุกบัญชีทดสอบ
const Password = "1234"

// Run ลบ/สร้างฐานข้อมูลใน dsn ใหม่ รัน migration แล้วใส่ข้อมูลสมมุติ
func Run(ctx context.Context, dsn string, box *secret.Box) error {
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		return err
	}
	if !safeName.MatchString(cfg.DBName) {
		return fmt.Errorf("devseed ลบฐานข้อมูลทิ้งก่อนสร้างใหม่ ชื่อฐานข้อมูลต้องลงท้าย _test (ได้ %q)", cfg.DBName)
	}
	admin := *cfg
	admin.DBName = ""
	root, err := store.Open(ctx, store.Config{DSN: admin.FormatDSN(), MaxOpenConns: 1})
	if err != nil {
		return err
	}
	defer root.Close()
	for _, q := range []string{"DROP DATABASE IF EXISTS `" + cfg.DBName + "`", "CREATE DATABASE `" + cfg.DBName + "` CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci"} {
		if _, err := root.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	db, err := store.Open(ctx, store.Config{DSN: dsn, MaxOpenConns: 2})
	if err != nil {
		return err
	}
	defer db.Close()
	r, err := ezcutdb.NewRunner(db, nil)
	if err != nil {
		return err
	}
	if _, err := r.Up(ctx); err != nil {
		return err
	}
	return seed(ctx, db, box)
}

func seed(ctx context.Context, db *sql.DB, box *secret.Box) error {
	stmts := []string{
		`INSERT INTO sites (id, code, name, created_at) VALUES (1, 'main', 'เว็บทดสอบ', NOW(3))`,
		`INSERT INTO site_settings (site_id, brand_name, marquee_text, deposit_bank_text, min_deposit) VALUES
		  (1, 'EZCUT ทดสอบ', 'ระบบทดสอบ: ข้อมูลทั้งหมดเป็นข้อมูลสมมุติ', 'ธนาคารสมมุติ 000-0-00000-0 (ทดสอบ)', 100)`,
		`INSERT INTO owners (id, site_id, code, name, credit_balance, created_at) VALUES (10, 1, 'demo', 'เจ้ามือทดสอบ', 52340.00, NOW(3))`,
		`INSERT INTO owner_settings (owner_id) VALUES (10)`,
		// ค่าบริการสมมุติ: 1% ของยอดรับไว้ + 10 บาทต่อผู้ใช้ (ตรวจหวยแล้วมีรายการหักเครดิต)
		`INSERT INTO owner_fee_settings (owner_id, mode, pct_kept, per_user) VALUES (10, 'percent', 1, 10)`,
		`INSERT INTO menus (code, name, group_name, for_role, sort_order) VALUES
		  ('home', 'หน้าหลัก', 'หน้าหลัก', 'A', 1), ('lottery_summary', 'ดูเลขทั้งหมด', 'ระบบหวย', 'A', 2),
		  ('lottery_game', 'สถานะหวย', 'ระบบหวย', 'A', 3), ('ticket', 'ดูโพย', 'ระบบหวย', 'A', 4),
		  ('ticket_add_dealer', 'แทงโพย', 'ระบบหวย', 'A', 5), ('ticket_sum', 'ยอดสรุปเป็นใบ', 'ระบบหวย', 'A', 6)`,
		`INSERT INTO rounds (id, owner_id, period_date, close_at, status, created_at) VALUES (77001, 10, '2026-12-16', '2026-12-16 15:00:00', 'open', NOW(3))`,
		`UPDATE owners SET current_round_id = 77001 WHERE id = 10`,
	}
	for _, q := range stmts {
		if _, err := db.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("%w\n%s", err, q)
		}
	}
	users := []struct {
		id         uint64
		role, code string
		name       string
		parent     any
	}{
		{1001, roles.Owner, "demo", "เจ้ามือทดสอบ", nil},
		{1002, roles.Staff, "A001", "พนักงานทดสอบ", nil},
		{2001, roles.Member, "M001", "สมาชิกทดสอบ 1", nil},
		{2002, roles.Member, "M002", "สมาชิกทดสอบ 2", nil},
		{3001, roles.SubMember, "S00101", "สมาชิกย่อยทดสอบ", uint64(2001)},
	}
	for _, u := range users {
		enc, err := box.Seal(Password, secret.AAD("users", u.id))
		if err != nil {
			return err
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO users (id, owner_id, role, code, name, password_enc, parent_id, created_at) VALUES (?, 10, ?, ?, ?, ?, ?, NOW(3))`,
			u.id, u.role, u.code, u.name, enc, u.parent); err != nil {
			return err
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO staff_permissions (user_id, menu_code, created_at)
		SELECT 1002, code, NOW(3) FROM menus`); err != nil {
		return err
	}
	// ราคาจ่าย/ส่วนลด (เหมือน mock ของหน้าเว็บ) สมาชิกย่อยได้ส่วนลดน้อยกว่าเอเย่นต์ 5%
	pays := [][3]string{{"1", "900", "30"}, {"2", "150", "30"}, {"3", "90", "28"}, {"4", "12", "10"}, {"5", "3.20", "12"},
		{"6", "150", "30"}, {"7", "90", "28"}, {"8", "4.20", "12"}, {"9", "450", "30"}, {"10", "450", "30"}}
	for _, set := range []struct {
		id, user uint64
		less     int
	}{{501, 2001, 0}, {502, 2002, 0}, {503, 3001, 5}, {504, 1001, 0}} { // 504 = ราคาตั้งสู้ของเจ้าของ (สู้บน/สู้ล่าง)
		if _, err := db.ExecContext(ctx, `INSERT INTO rate_sets (id, owner_id, user_id, created_at) VALUES (?, 10, ?, NOW(3))`, set.id, set.user); err != nil {
			return err
		}
		for _, p := range pays {
			if _, err := db.ExecContext(ctx, `INSERT INTO rate_set_items (rate_set_id, bet_type_id, pay_rate, discount_pct) VALUES (?, ?, ?, ? - ?)`,
				set.id, p[0], p[1], p[2], set.less); err != nil {
				return err
			}
		}
		if _, err := db.ExecContext(ctx, `UPDATE users SET current_rate_set_id = ? WHERE id = ?`, set.id, set.user); err != nil {
			return err
		}
	}
	for _, q := range []string{
		// เพดานยอดรับต่อเลข (สมาชิกแทงเอง)
		`INSERT INTO owner_bet_caps (owner_id, bet_type_id, max_per_number) VALUES
		  (10, 1, 5000), (10, 2, 5000), (10, 3, 1000), (10, 4, 10000), (10, 5, 20000), (10, 6, 5000), (10, 7, 10000), (10, 8, 20000), (10, 9, 3000), (10, 10, 3000)`,
		// เลขอั้น / เลขเต็ม / เลขเฝ้าระวัง ของงวด
		`INSERT INTO round_number_limits (round_id, bet_type_id, number, kind, pay_pct, pay_rate, created_at) VALUES
		  (77001, 1, '123', 'reduced', 50, NULL, NOW(3)), (77001, 1, '456', 'reduced', 50, NULL, NOW(3)), (77001, 2, '123', 'reduced', 50, NULL, NOW(3)),
		  (77001, 3, '99', 'reduced', NULL, 45, NOW(3)), (77001, 7, '00', 'closed', NULL, NULL, NOW(3)), (77001, 3, '13', 'watch', NULL, NULL, NOW(3))`,
		// เจ้ามือแทงออกนอกระบบ 1 ราย พร้อมราคา (3 บน จ่าย 800 ลด 20%, 2 ล่าง จ่าย 70 ลด 10%)
		`INSERT INTO dealers (id, owner_id, kind, name, created_at) VALUES (801, 10, 'external', 'เจ้ามือ C', NOW(3))`,
		`INSERT INTO rate_sets (id, owner_id, dealer_id, created_at) VALUES (601, 10, 801, NOW(3))`,
		`INSERT INTO rate_set_items (rate_set_id, bet_type_id, pay_rate, discount_pct) VALUES (601, 1, 800, 20), (601, 7, 70, 10)`,
		`UPDATE dealers SET current_rate_set_id = 601 WHERE id = 801`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	if err := seedTarget(ctx, db, box, pays); err != nil {
		return err
	}

	enc, err := box.Seal(Password, secret.AAD("masters", 9001))
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT INTO masters (id, code, name, password_enc, created_at) VALUES (9001, 'MASTER', 'ผู้ดูแลระบบ', ?, NOW(3))`, enc)
	return err
}

// seedTarget เว็บปลายทางในระบบ "เจ้ามือ B" (owner 11) งวดวันที่เดียวกับ demo สำหรับทดสอบส่งผ่านเว็บ
// บัญชีเจ้าของ webb และบัญชีสมาชิก B001 (รับโพยที่ส่งผ่านเว็บ ไม่รับอัตโนมัติ) รหัสผ่านเดียวกับบัญชีอื่น
// เว็บ demo มีเจ้ามือแทงออกในระบบ 802 ผูกกับ B001 (3 บน จ่าย 800 ลด 20%, 2 ล่าง จ่าย 70 ลด 10%)
func seedTarget(ctx context.Context, db *sql.DB, box *secret.Box, pays [][3]string) error {
	for _, q := range []string{
		`INSERT INTO owners (id, site_id, code, name, credit_balance, created_at) VALUES (11, 1, 'webb', 'เจ้ามือ B', 10000.00, NOW(3))`,
		`INSERT INTO owner_settings (owner_id) VALUES (11)`,
		`INSERT INTO rounds (id, owner_id, period_date, close_at, status, created_at) VALUES (88001, 11, '2026-12-16', '2026-12-16 15:00:00', 'open', NOW(3))`,
		`UPDATE owners SET current_round_id = 88001 WHERE id = 11`,
		`INSERT INTO round_number_limits (round_id, bet_type_id, number, kind, pay_pct, pay_rate, created_at) VALUES (88001, 1, '111', 'closed', NULL, NULL, NOW(3))`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("%w\n%s", err, q)
		}
	}
	for _, u := range []struct {
		id         uint64
		role, code string
		name       string
	}{{1101, roles.Owner, "webb", "เจ้ามือ B"}, {5001, roles.Member, "B001", "บัญชีรับจากเว็บ demo"}} {
		enc, err := box.Seal(Password, secret.AAD("users", u.id))
		if err != nil {
			return err
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO users (id, owner_id, role, code, name, password_enc, created_at) VALUES (?, 11, ?, ?, ?, ?, NOW(3))`,
			u.id, u.role, u.code, u.name, enc); err != nil {
			return err
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO rate_sets (id, owner_id, user_id, created_at) VALUES (505, 11, 5001, NOW(3))`); err != nil {
		return err
	}
	for _, p := range pays {
		if _, err := db.ExecContext(ctx, `INSERT INTO rate_set_items (rate_set_id, bet_type_id, pay_rate, discount_pct) VALUES (505, ?, ?, ?)`, p[0], p[1], p[2]); err != nil {
			return err
		}
	}
	for _, q := range []string{
		`UPDATE users SET current_rate_set_id = 505 WHERE id = 5001`,
		`INSERT INTO dealers (id, owner_id, kind, name, target_owner_id, target_user_id, created_at) VALUES (802, 10, 'in_system', '', 11, 5001, NOW(3))`,
		`INSERT INTO rate_sets (id, owner_id, dealer_id, created_at) VALUES (602, 10, 802, NOW(3))`,
		`INSERT INTO rate_set_items (rate_set_id, bet_type_id, pay_rate, discount_pct) VALUES (602, 1, 800, 20), (602, 7, 70, 10)`,
		`UPDATE dealers SET current_rate_set_id = 602 WHERE id = 802`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("%w\n%s", err, q)
		}
	}
	return nil
}
