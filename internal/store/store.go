// Package store เปิดการเชื่อมต่อ MySQL ของ ezcut_db (ตัวเดียวในระบบที่แตะ DB)
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync/atomic"
	"time"
	_ "time/tzdata" // Windows ไม่มีฐานข้อมูล timezone ในเครื่อง

	"github.com/go-sql-driver/mysql"
)

// Bangkok เวลาไทย ใช้ทั้งระบบ (DATETIME(3) เก็บเป็นเวลาไทย)
var Bangkok = mustLoad("Asia/Bangkok")

func mustLoad(name string) *time.Location {
	loc, err := time.LoadLocation(name)
	if err != nil {
		panic(err)
	}
	return loc
}

// Config ค่าการเชื่อมต่อ (DSN ในรูปแบบของ go-sql-driver/mysql)
type Config struct {
	DSN          string
	MaxOpenConns int
}

// Open เปิด pool และเช็กว่าต่อได้ บังคับค่าที่ระบบต้องใช้ทุก connection:
// เวลาไทย, parseTime, utf8mb4 และ sql_mode แบบเข้มงวด (ค่าผิดชนิดต้อง error ไม่ใช่ตัดทิ้งเงียบ ๆ)
func Open(ctx context.Context, c Config) (*sql.DB, error) {
	cfg, err := mysql.ParseDSN(c.DSN)
	if err != nil {
		return nil, fmt.Errorf("EZCUT_DB_DSN ไม่ถูกต้อง: %w", err)
	}
	cfg.ParseTime = true
	cfg.Loc = Bangkok
	cfg.Collation = "utf8mb4_0900_ai_ci"
	if cfg.Params == nil {
		cfg.Params = map[string]string{}
	}
	cfg.Params["time_zone"] = "'+07:00'"
	cfg.Params["sql_mode"] = "'STRICT_TRANS_TABLES,NO_ZERO_IN_DATE,NO_ZERO_DATE,ERROR_FOR_DIVISION_BY_ZERO,NO_ENGINE_SUBSTITUTION,ONLY_FULL_GROUP_BY'"
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(connector)
	if c.MaxOpenConns <= 0 {
		c.MaxOpenConns = 32
	}
	db.SetMaxOpenConns(c.MaxOpenConns)
	db.SetMaxIdleConns(c.MaxOpenConns)
	db.SetConnMaxIdleTime(5 * time.Minute)
	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		db.Close()
		return nil, fmt.Errorf("ต่อ MySQL ไม่ได้ (%s@%s/%s): %w", cfg.User, cfg.Addr, cfg.DBName, err)
	}
	return db, nil
}

// InTx รัน fn ใน transaction: fn คืน error = rollback, ไม่มี error = commit
func InTx(ctx context.Context, db *sql.DB, fn func(tx *sql.Tx) error) error {
	return inTx(ctx, db, nil, fn)
}

func inTx(ctx context.Context, db *sql.DB, opts *sql.TxOptions, fn func(tx *sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, opts)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// InTxRetry transaction แบบ READ COMMITTED (ไม่ล็อกช่องว่างระหว่างแถว ลด deadlock ตอนบันทึกพร้อมกัน)
// และลองใหม่เมื่อ MySQL ตัด transaction เพราะ deadlock / รอ lock นานเกิน (สูงสุด attempts ครั้ง)
// ใช้กับงานที่ล็อกแถวที่อ่านเอง (SELECT ... FOR UPDATE / FOR SHARE) ไม่พึ่งการอ่านซ้ำได้ค่าเดิม
// fn ต้องทำซ้ำได้ (ไม่มีผลข้างเคียงนอก transaction)
func InTxRetry(ctx context.Context, db *sql.DB, attempts int, fn func(tx *sql.Tx) error) error {
	var err error
	opts := &sql.TxOptions{Isolation: sql.LevelReadCommitted}
	for i := 0; i < attempts; i++ {
		if err = inTx(ctx, db, opts, fn); !Retryable(err) {
			return err
		}
		retries.Add(1)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(10*(i+1)) * time.Millisecond):
		}
	}
	return err
}

var retries atomic.Int64

// Retries จำนวนครั้งที่ InTxRetry ต้องลองใหม่ตั้งแต่เริ่ม process (เทสต์ใช้ตรวจว่าไม่มี deadlock ที่ถูกกลบไว้)
func Retries() int64 { return retries.Load() }

// Retryable error ที่ลอง transaction ใหม่ได้ (1213 deadlock, 1205 lock wait timeout)
func Retryable(err error) bool {
	var me *mysql.MySQLError
	return errors.As(err, &me) && (me.Number == 1213 || me.Number == 1205)
}
