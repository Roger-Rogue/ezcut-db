// Package ezcutdb ฝังไฟล์ migration ของ ezcut_db ไว้ใน binary และผูกเงื่อนไขของแต่ละขั้น
package ezcutdb

import (
	"context"
	"database/sql"
	"embed"
	"fmt"

	"github.com/Roger-Rogue/ezcut-db/internal/migrate"
	"github.com/Roger-Rogue/ezcut-db/internal/passwords"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// NewRunner ตัวรัน migration ของ ezcut_db (log = nil ไม่แจ้งความคืบหน้า)
func NewRunner(db *sql.DB, log func(msg string, args ...any)) (*migrate.Runner, error) {
	ms, err := migrate.Load(migrationFiles, "migrations")
	if err != nil {
		return nil, err
	}
	return &migrate.Runner{
		DB:         db,
		Migrations: ms,
		Log:        log,
		Pre: map[int]migrate.Precondition{
			5: noLegacyPasswords,
		},
	}, nil
}

// ขั้น 0005 ลบ password_scheme: ต้องแปลงรหัสผ่าน RSA ครบก่อน ไม่งั้นรหัสผ่านที่ย้ายมาจะใช้ไม่ได้
func noLegacyPasswords(ctx context.Context, db *sql.DB) error {
	n, err := passwords.CountLegacy(ctx, db)
	if err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("ยังมีรหัสผ่าน RSA ของระบบเดิม %d แถว ให้รัน ezcut-db passwords convert -rsa-key <ไฟล์> -apply ก่อน", n)
	}
	return nil
}
