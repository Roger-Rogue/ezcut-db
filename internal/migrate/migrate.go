// Package migrate รันไฟล์ migration ของ ezcut_db ตามลำดับเลข และจดไว้ในตาราง schema_migrations
//
//   - ไฟล์ชื่อ NNNN_ชื่อ.sql อยู่ในโฟลเดอร์ migrations ของ repo (ฝังไว้ใน binary)
//   - ฐานข้อมูลที่ยังไม่มี schema_migrations แต่มีตาราง owners แล้ว (ย้ายข้อมูลจากระบบเดิมมาแล้ว)
//     ถือว่าผ่านขั้น 1 (โครงตั้งต้น) โดยไม่รันซ้ำ
//   - ขั้นที่ต้องมีเงื่อนไขก่อนรัน (เช่น แปลงรหัสผ่านครบแล้ว) ใส่ Precondition ไว้ หยุดพร้อมบอกเหตุผลถ้าไม่ผ่าน
//   - DDL ของ MySQL commit เอง รันพลางกลางไฟล์ไม่ได้ จึงให้แต่ละไฟล์สั้นและบอกคำสั่งที่พังชัด ๆ
package migrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Migration 1 ไฟล์
type Migration struct {
	Version int
	Name    string
	SQL     string
}

// Precondition เช็กก่อนรันขั้นนั้น คืน error = ยังรันไม่ได้
type Precondition func(ctx context.Context, db *sql.DB) error

// BaselineVersion ขั้นโครงตั้งต้น (ข้ามได้ถ้าย้ายข้อมูลมาแล้ว)
const BaselineVersion = 1

var fileName = regexp.MustCompile(`^(\d{4})_([a-z0-9_]+)\.sql$`)

// Load อ่านไฟล์ migration ทั้งหมดในโฟลเดอร์ dir ของ fsys เรียงตามเลข
func Load(fsys fs.FS, dir string) ([]Migration, error) {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return nil, err
	}
	var out []Migration
	seen := map[int]string{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		m := fileName.FindStringSubmatch(e.Name())
		if m == nil {
			return nil, fmt.Errorf("ชื่อไฟล์ migration ไม่ถูกรูปแบบ NNNN_ชื่อ.sql: %s", e.Name())
		}
		v, _ := strconv.Atoi(m[1])
		if prev, dup := seen[v]; dup {
			return nil, fmt.Errorf("migration เลข %d ซ้ำ: %s กับ %s", v, prev, e.Name())
		}
		seen[v] = e.Name()
		body, err := fs.ReadFile(fsys, path.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		out = append(out, Migration{Version: v, Name: m[2], SQL: string(body)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Version < out[j].Version })
	return out, nil
}

// Split แยกไฟล์ SQL เป็นคำสั่ง: ตัด comment (-- และ /* */) แล้วแบ่งที่ ; ที่ไม่อยู่ในเครื่องหมายคำพูด
func Split(src string) []string {
	var stmts []string
	var b strings.Builder
	flush := func() {
		if s := strings.TrimSpace(b.String()); s != "" {
			stmts = append(stmts, s)
		}
		b.Reset()
	}
	var quote rune // ', " หรือ ` ที่เปิดอยู่
	rs := []rune(src)
	for i := 0; i < len(rs); i++ {
		c := rs[i]
		next := rune(0)
		if i+1 < len(rs) {
			next = rs[i+1]
		}
		switch {
		case quote != 0:
			b.WriteRune(c)
			if c == '\\' && quote != '`' && i+1 < len(rs) {
				b.WriteRune(next)
				i++
			} else if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"' || c == '`':
			quote = c
			b.WriteRune(c)
		case c == '-' && next == '-':
			for i < len(rs) && rs[i] != '\n' {
				i++
			}
			b.WriteRune('\n')
		case c == '/' && next == '*':
			i += 2
			for i+1 < len(rs) && !(rs[i] == '*' && rs[i+1] == '/') {
				i++
			}
			i++
			b.WriteRune(' ')
		case c == ';':
			flush()
		default:
			b.WriteRune(c)
		}
	}
	flush()
	return stmts
}

// Runner รัน migration กับฐานข้อมูลที่ต่ออยู่
type Runner struct {
	DB         *sql.DB
	Migrations []Migration
	Pre        map[int]Precondition
	// Log แจ้งความคืบหน้า (nil = ไม่แจ้ง)
	Log func(msg string, args ...any)
}

// Applied ขั้นที่รันแล้ว พร้อมเวลา
type Applied struct {
	Version   int
	Name      string
	AppliedAt time.Time
	Baseline  bool
}

const createTable = `CREATE TABLE IF NOT EXISTS schema_migrations (
  version     INT UNSIGNED NOT NULL,
  name        VARCHAR(100) NOT NULL,
  applied_at  DATETIME(3) NOT NULL,
  is_baseline TINYINT(1) NOT NULL DEFAULT 0,
  PRIMARY KEY (version)
) ENGINE=InnoDB`

func (r *Runner) log(msg string, args ...any) {
	if r.Log != nil {
		r.Log(msg, args...)
	}
}

func (r *Runner) tableExists(ctx context.Context, name string) (bool, error) {
	var n int
	err := r.DB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ?`, name).Scan(&n)
	return n > 0, err
}

// Status ขั้นที่รันแล้ว (ยังไม่มีตาราง schema_migrations = ยังไม่เคยรัน)
func (r *Runner) Status(ctx context.Context) ([]Applied, error) {
	ok, err := r.tableExists(ctx, "schema_migrations")
	if err != nil || !ok {
		return nil, err
	}
	rows, err := r.DB.QueryContext(ctx, `SELECT version, name, applied_at, is_baseline FROM schema_migrations ORDER BY version`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Applied
	for rows.Next() {
		var a Applied
		if err := rows.Scan(&a.Version, &a.Name, &a.AppliedAt, &a.Baseline); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ErrPrecondition ขั้นถัดไปยังรันไม่ได้ (ขั้นก่อนหน้ารันครบแล้ว)
var ErrPrecondition = errors.New("ยังไม่ผ่านเงื่อนไขของขั้นถัดไป")

// Up รันขั้นที่ยังไม่ได้รันตามลำดับ คืนเลขขั้นที่รันในครั้งนี้
func (r *Runner) Up(ctx context.Context) ([]int, error) {
	if _, err := r.DB.ExecContext(ctx, createTable); err != nil {
		return nil, fmt.Errorf("สร้าง schema_migrations: %w", err)
	}
	applied, err := r.Status(ctx)
	if err != nil {
		return nil, err
	}
	done := map[int]bool{}
	for _, a := range applied {
		done[a.Version] = true
	}
	if len(applied) == 0 {
		migrated, err := r.tableExists(ctx, "owners")
		if err != nil {
			return nil, err
		}
		if migrated {
			if _, err := r.DB.ExecContext(ctx,
				`INSERT INTO schema_migrations (version, name, applied_at, is_baseline) VALUES (?, 'baseline', NOW(3), 1)`, BaselineVersion); err != nil {
				return nil, err
			}
			done[BaselineVersion] = true
			r.log("ฐานข้อมูลมีตารางอยู่แล้ว ถือว่าผ่านขั้นโครงตั้งต้น", "version", BaselineVersion)
		}
	}

	var ran []int
	for _, m := range r.Migrations {
		if done[m.Version] {
			continue
		}
		if pre := r.Pre[m.Version]; pre != nil {
			if err := pre(ctx, r.DB); err != nil {
				return ran, fmt.Errorf("%w: ขั้น %04d_%s: %v", ErrPrecondition, m.Version, m.Name, err)
			}
		}
		stmts := Split(m.SQL)
		for i, s := range stmts {
			if _, err := r.DB.ExecContext(ctx, s); err != nil {
				return ran, fmt.Errorf("ขั้น %04d_%s คำสั่งที่ %d/%d ไม่สำเร็จ: %w\n%s", m.Version, m.Name, i+1, len(stmts), err, firstLine(s))
			}
		}
		if _, err := r.DB.ExecContext(ctx,
			`INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, NOW(3))`, m.Version, m.Name); err != nil {
			return ran, err
		}
		r.log("รันแล้ว", "version", m.Version, "name", m.Name, "statements", len(stmts))
		ran = append(ran, m.Version)
	}
	return ran, nil
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return line
}
