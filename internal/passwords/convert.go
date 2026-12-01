// Package passwords แปลงรหัสผ่าน RSA ที่ย้ายมาจากระบบเดิมเป็น AES-256-GCM (ต้องทำก่อน migration 0005)
//
// ไม่พิมพ์รหัสผ่านหรือค่าที่เข้ารหัสออกมา รายงานแค่จำนวนและ id ของแถวที่ถอดไม่ได้
package passwords

import (
	"context"
	"crypto/rsa"
	"database/sql"
	"errors"
	"fmt"

	"github.com/Roger-Rogue/ezcut-db/internal/secret"
	"github.com/Roger-Rogue/ezcut-db/internal/store"
)

// Tables ตารางที่มีรหัสผ่าน (dealers.target_password_enc ตัดไปแล้วในขั้น 0002)
var Tables = []string{"users", "masters"}

// Result ผลของ 1 ตาราง
type Result struct {
	Table     string
	Legacy    int      // แถวที่ยังเป็น rsa
	Converted int      // แปลงได้ (โหมด apply = เขียนแล้ว)
	FailedIDs []uint64 // ถอดค่าเดิมไม่ได้ (ระบบเดิมก็ล็อกอินด้วยรหัสนี้ไม่ได้)
}

// Options ตัวเลือกการแปลง
type Options struct {
	// Apply เขียนลง DB (false = ลองถอดและเข้ารหัสใหม่ทุกแถวโดยไม่เขียน)
	Apply bool
	// ClearFailed แถวที่ถอดไม่ได้ให้ล้างรหัสผ่านเป็นว่าง (ผู้ใช้ต้องให้เจ้าของตั้งรหัสใหม่) ถ้าไม่ตั้ง แถวที่ถอดไม่ได้ทำให้ไม่เขียนทั้งตาราง
	ClearFailed bool
}

// ErrAlreadyDone ขั้น 0005 รันไปแล้ว ไม่มีคอลัมน์ password_scheme
var ErrAlreadyDone = errors.New("ไม่มีคอลัมน์ password_scheme แล้ว (แปลงและรัน migration 0005 ไปแล้ว)")

// HasSchemeColumn ตารางยังมีคอลัมน์ password_scheme ไหม
func HasSchemeColumn(ctx context.Context, db *sql.DB, table string) (bool, error) {
	var n int
	err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.COLUMNS
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND COLUMN_NAME = 'password_scheme'`, table).Scan(&n)
	return n > 0, err
}

// CountLegacy จำนวนแถวที่ยังเป็น rsa ทุกตาราง (0 ถ้าไม่มีคอลัมน์แล้ว)
func CountLegacy(ctx context.Context, db *sql.DB) (int, error) {
	total := 0
	for _, t := range Tables {
		has, err := HasSchemeColumn(ctx, db, t)
		if err != nil {
			return 0, err
		}
		if !has {
			continue
		}
		var n int
		// ชื่อตารางมาจากรายการคงที่ด้านบน ไม่ได้มาจากผู้ใช้
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+t+` WHERE password_scheme = 'rsa'`).Scan(&n); err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}

type row struct {
	id  uint64
	enc string
}

// Convert แปลงทุกตารางใน Tables
func Convert(ctx context.Context, db *sql.DB, key *rsa.PrivateKey, box *secret.Box, opt Options) ([]Result, error) {
	var out []Result
	for _, t := range Tables {
		has, err := HasSchemeColumn(ctx, db, t)
		if err != nil {
			return out, err
		}
		if !has {
			return out, ErrAlreadyDone
		}
		r, err := convertTable(ctx, db, t, key, box, opt)
		out = append(out, r)
		if err != nil {
			return out, err
		}
	}
	return out, nil
}

func convertTable(ctx context.Context, db *sql.DB, table string, key *rsa.PrivateKey, box *secret.Box, opt Options) (Result, error) {
	res := Result{Table: table}
	rows, err := db.QueryContext(ctx, `SELECT id, password_enc FROM `+table+` WHERE password_scheme = 'rsa' AND password_enc IS NOT NULL ORDER BY id`)
	if err != nil {
		return res, err
	}
	var legacy []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.enc); err != nil {
			rows.Close()
			return res, err
		}
		legacy = append(legacy, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return res, err
	}
	res.Legacy = len(legacy)

	type update struct {
		id  uint64
		enc sql.NullString
	}
	updates := make([]update, 0, len(legacy))
	for _, r := range legacy {
		plain, err := secret.DecryptLegacy(key, r.enc)
		if err != nil {
			res.FailedIDs = append(res.FailedIDs, r.id)
			continue
		}
		aad := secret.AAD(table, r.id)
		enc, err := box.Seal(plain, aad)
		if err != nil {
			res.FailedIDs = append(res.FailedIDs, r.id)
			continue
		}
		// เช็กว่าถอดกลับได้ค่าเดิมก่อนเขียน
		if back, err := box.Open(enc, aad); err != nil || !secret.Equal(back, plain) {
			return res, fmt.Errorf("%s id %d: ถอดค่าที่เพิ่งเข้ารหัสไม่ได้", table, r.id)
		}
		updates = append(updates, update{id: r.id, enc: sql.NullString{String: enc, Valid: true}})
	}
	res.Converted = len(updates)

	if !opt.Apply {
		return res, nil
	}
	if len(res.FailedIDs) > 0 && !opt.ClearFailed {
		res.Converted = 0
		return res, fmt.Errorf("%s: ถอดค่าเดิมไม่ได้ %d แถว ยังไม่เขียนตารางนี้ (ใส่ -clear-failed เพื่อล้างรหัสผ่านของแถวเหล่านี้ให้ตั้งใหม่)", table, len(res.FailedIDs))
	}
	for _, id := range res.FailedIDs {
		updates = append(updates, update{id: id})
	}
	err = store.InTx(ctx, db, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `UPDATE `+table+`
			SET password_enc = ?, password_scheme = IF(? IS NULL, NULL, 'aes_gcm')
			WHERE id = ? AND password_scheme = 'rsa'`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, u := range updates {
			r, err := stmt.ExecContext(ctx, u.enc, u.enc, u.id)
			if err != nil {
				return err
			}
			if n, _ := r.RowsAffected(); n != 1 {
				return fmt.Errorf("%s id %d: ถูกแก้ระหว่างแปลง (ไม่ใช่ rsa แล้ว) ลองรันใหม่", table, u.id)
			}
		}
		return nil
	})
	if err != nil {
		res.Converted = 0
	}
	return res, err
}
