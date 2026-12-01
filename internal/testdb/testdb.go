// Package testdb สร้างฐานข้อมูลทดสอบชั่วคราวสำหรับเทสต์ (ใส่ข้อมูลสมมุติเท่านั้น)
//
// ตั้ง EZCUT_DB_TEST_DSN เช่น root@tcp(127.0.0.1:3306)/ezcut_db_test
// ชื่อฐานข้อมูลใน DSN ต้องลงท้าย _test (กันเผลอชี้ไปฐานข้อมูลจริง) แต่ละเทสต์ได้ฐานข้อมูลชื่อ <ชื่อนั้น>_<สุ่ม>
// และลบทิ้งเมื่อเทสต์จบ ไม่ตั้ง env = ข้ามเทสต์ที่ต้องใช้ DB
package testdb

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"regexp"
	"testing"

	"github.com/go-sql-driver/mysql"

	"github.com/Roger-Rogue/ezcut-db/internal/store"
)

var safeName = regexp.MustCompile(`^[a-z0-9_]+_test$`)

// New ฐานข้อมูลว่าง (ยังไม่มีตาราง)
func New(t testing.TB) *sql.DB {
	t.Helper()
	dsn := envDSN(t)
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatalf("EZCUT_DB_TEST_DSN ไม่ถูกต้อง: %v", err)
	}
	if !safeName.MatchString(cfg.DBName) {
		t.Fatalf("ชื่อฐานข้อมูลใน EZCUT_DB_TEST_DSN ต้องเป็น a-z0-9_ และลงท้าย _test (ได้ %q)", cfg.DBName)
	}
	suffix := make([]byte, 4)
	_, _ = rand.Read(suffix)
	name := cfg.DBName + "_" + hex.EncodeToString(suffix)

	ctx := context.Background()
	admin := *cfg
	admin.DBName = ""
	root, err := store.Open(ctx, store.Config{DSN: admin.FormatDSN(), MaxOpenConns: 2})
	if err != nil {
		t.Fatalf("ต่อ MySQL ของเทสต์ไม่ได้: %v", err)
	}
	// ชื่อผ่าน safeName + hex แล้ว ใส่ในคำสั่งได้
	if _, err := root.ExecContext(ctx, "CREATE DATABASE `"+name+"` CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci"); err != nil {
		root.Close()
		t.Fatalf("สร้างฐานข้อมูลทดสอบไม่ได้: %v", err)
	}
	own := *cfg
	own.DBName = name
	db, err := store.Open(ctx, store.Config{DSN: own.FormatDSN(), MaxOpenConns: 8})
	if err != nil {
		t.Fatalf("ต่อฐานข้อมูลทดสอบไม่ได้: %v", err)
	}
	t.Cleanup(func() {
		db.Close()
		_, _ = root.ExecContext(context.Background(), "DROP DATABASE `"+name+"`")
		root.Close()
	})
	return db
}

// Exec รันหลายคำสั่งตามลำดับ เทสต์ล้มถ้าคำสั่งใดพัง
func Exec(t testing.TB, db *sql.DB, stmts ...string) {
	t.Helper()
	for _, s := range stmts {
		if _, err := db.ExecContext(context.Background(), s); err != nil {
			t.Fatalf("%v\n%s", err, s)
		}
	}
}
