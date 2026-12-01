package testdb

import (
	"os"
	"testing"
)

func envDSN(t testing.TB) string {
	dsn := os.Getenv("EZCUT_DB_TEST_DSN")
	if dsn == "" {
		t.Skip("ไม่ได้ตั้ง EZCUT_DB_TEST_DSN ข้ามเทสต์ที่ต้องใช้ MySQL")
	}
	return dsn
}
