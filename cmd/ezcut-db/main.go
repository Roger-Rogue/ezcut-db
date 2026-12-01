// คำสั่ง ezcut-db: service ตัวเดียวที่แตะ MySQL ของระบบ ezcut ให้ ezcut-core เรียกผ่าน gRPC
//
//	ezcut-db serve                     เปิด gRPC (ต้องรัน migration ครบก่อน)
//	ezcut-db migrate [status|up]       ดู / รัน migration ที่ยังไม่ได้รัน
//	ezcut-db passwords convert ...     แปลงรหัสผ่าน RSA ของระบบเดิมเป็น AES-256-GCM (ก่อน migration 0005)
//	ezcut-db keygen [-write .env]      สร้าง EZCUT_DB_PASSWORD_KEY ใหม่
//
// ค่าตั้งอ่านจาก env หรือไฟล์ .env ในโฟลเดอร์ที่รัน (.env อยู่ใน .gitignore)
package main

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"google.golang.org/grpc"

	ezcutdb "github.com/Roger-Rogue/ezcut-db"
	dbv1 "github.com/Roger-Rogue/ezcut-db/gen/ezcut/db/v1"
	"github.com/Roger-Rogue/ezcut-db/internal/auth"
	"github.com/Roger-Rogue/ezcut-db/internal/betout"
	"github.com/Roger-Rogue/ezcut-db/internal/bets"
	"github.com/Roger-Rogue/ezcut-db/internal/credit"
	"github.com/Roger-Rogue/ezcut-db/internal/dealers"
	"github.com/Roger-Rogue/ezcut-db/internal/devseed"
	"github.com/Roger-Rogue/ezcut-db/internal/ids"
	"github.com/Roger-Rogue/ezcut-db/internal/master"
	"github.com/Roger-Rogue/ezcut-db/internal/members"
	"github.com/Roger-Rogue/ezcut-db/internal/migrate"
	"github.com/Roger-Rogue/ezcut-db/internal/passwords"
	"github.com/Roger-Rogue/ezcut-db/internal/roundadmin"
	"github.com/Roger-Rogue/ezcut-db/internal/rounds"
	"github.com/Roger-Rogue/ezcut-db/internal/secret"
	"github.com/Roger-Rogue/ezcut-db/internal/server"
	"github.com/Roger-Rogue/ezcut-db/internal/settings"
	"github.com/Roger-Rogue/ezcut-db/internal/site"
	"github.com/Roger-Rogue/ezcut-db/internal/store"
	"github.com/Roger-Rogue/ezcut-db/internal/summary"
	"github.com/Roger-Rogue/ezcut-db/internal/tickets"
)

const defaultDSN = "root@tcp(127.0.0.1:3306)/ezcut_db"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	loadDotEnv(".env")
	var code int
	switch os.Args[1] {
	case "serve":
		code = runServe(os.Args[2:])
	case "migrate":
		code = runMigrate(os.Args[2:])
	case "passwords":
		code = runPasswords(os.Args[2:])
	case "keygen":
		code = runKeygen(os.Args[2:])
	case "devseed":
		code = runDevseed()
	default:
		usage()
		code = 2
	}
	os.Exit(code)
}

func usage() {
	fmt.Fprintln(os.Stderr, `ใช้: ezcut-db serve [-addr HOST:PORT]
     ezcut-db migrate [status|up]
     ezcut-db passwords convert -rsa-key FILE [-apply] [-clear-failed]
     ezcut-db keygen [-write .env]
     ezcut-db devseed                 (ลบ/สร้างฐานข้อมูลทดสอบใหม่ด้วยข้อมูลสมมุติ ชื่อ DB ต้องลงท้าย _test)

env: EZCUT_DB_DSN (ค่าเริ่มต้น `+defaultDSN+`), EZCUT_DB_ADDR, EZCUT_DB_TOKEN, EZCUT_DB_PASSWORD_KEY, EZCUT_DB_SESSION_IDLE`)
}

func openDB(ctx context.Context) (*sql.DB, error) {
	db, err := store.Open(ctx, store.Config{DSN: envOr("EZCUT_DB_DSN", defaultDSN)})
	return db, err
}

// runServe เปิด gRPC ให้ ezcut-core เรียก
//
//	EZCUT_DB_ADDR    ที่อยู่ที่ฟัง (ค่าเริ่มต้น 127.0.0.1:7102)
//	EZCUT_DB_TOKEN   token ที่ core ต้องส่งมา (ต้องมีถ้าฟังที่ address นอกเครื่อง)
//	EZCUT_DB_PASSWORD_KEY  key เข้ารหัสรหัสผ่าน (ต้องมี)
//	EZCUT_DB_SESSION_IDLE  session หมดอายุเมื่อไม่ได้ใช้งานเกินเท่านี้ (ค่าเริ่มต้น 2h)
//	EZCUT_DB_NODE          เลข node ของ id (0-1023 ค่าเริ่มต้น 1) ezcut-db หลายตัวที่เขียน DB เดียวกันต้องไม่ซ้ำกัน
func runServe(args []string) int {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := fs.String("addr", envOr("EZCUT_DB_ADDR", "127.0.0.1:7102"), "ที่อยู่ที่ฟัง")
	_ = fs.Parse(args)
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	token := os.Getenv("EZCUT_DB_TOKEN")

	host, _, err := net.SplitHostPort(*addr)
	if err != nil {
		log.Error("addr ไม่ถูกต้อง", "addr", *addr)
		return 2
	}
	if ip := net.ParseIP(host); token == "" && (ip == nil || !ip.IsLoopback()) {
		log.Error("ฟังที่ address นอกเครื่องต้องตั้ง EZCUT_DB_TOKEN", "addr", *addr)
		return 2
	}

	box, err := secret.NewBox(os.Getenv("EZCUT_DB_PASSWORD_KEY"))
	if err != nil {
		log.Error(err.Error())
		return 2
	}
	idle, err := time.ParseDuration(envOr("EZCUT_DB_SESSION_IDLE", "2h"))
	if err != nil || idle < time.Minute {
		log.Error("EZCUT_DB_SESSION_IDLE ไม่ถูกต้อง (เช่น 2h, 90m)")
		return 2
	}

	node, err := strconv.Atoi(envOr("EZCUT_DB_NODE", "1"))
	if err != nil {
		log.Error("EZCUT_DB_NODE ต้องเป็นตัวเลข 0-1023")
		return 2
	}
	gen, err := ids.New(node)
	if err != nil {
		log.Error(err.Error())
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	db, err := openDB(ctx)
	if err != nil {
		log.Error("ต่อฐานข้อมูลไม่ได้", "error", err.Error())
		return 1
	}
	defer db.Close()
	if pending, err := pendingMigrations(ctx, db); err != nil {
		log.Error("อ่านสถานะ migration ไม่ได้", "error", err.Error())
		return 1
	} else if len(pending) > 0 {
		log.Error("ยังมี migration ที่ไม่ได้รัน ให้รัน ezcut-db migrate up ก่อน", "pending", pending)
		return 1
	}

	lis, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Error("เปิด port ไม่ได้", "error", err.Error())
		return 1
	}
	g := server.New(token, services(db, box, gen, idle, log))
	go func() {
		<-ctx.Done()
		log.Info("กำลังปิด รอคำขอที่ค้างอยู่ไม่เกิน 30 วินาที")
		done := make(chan struct{})
		go func() { g.GracefulStop(); close(done) }()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			g.Stop()
		}
	}()
	log.Info("ezcut-db serve", "addr", lis.Addr().String(), "token", token != "", "session_idle", idle.String())
	if err := g.Serve(lis); err != nil {
		log.Error("serve", "error", err.Error())
		return 1
	}
	return 0
}

// services บริการทั้งหมดที่ serve เปิด (เพิ่มบริการใหม่ที่นี่ และใน main_test.go)
func services(db *sql.DB, box *secret.Box, gen *ids.Generator, idle time.Duration, log *slog.Logger) func(*grpc.Server) {
	return func(g *grpc.Server) {
		dbv1.RegisterAuthServiceServer(g, auth.New(db, box, auth.Config{Idle: idle}, log))
		dbv1.RegisterSiteServiceServer(g, site.New(db, log))
		dbv1.RegisterRoundServiceServer(g, rounds.New(db, log))
		dbv1.RegisterBetServiceServer(g, bets.New(db, gen, log))
		dbv1.RegisterQueueServiceServer(g, bets.NewQueue(db, log))
		dbv1.RegisterSummaryServiceServer(g, summary.New(db, log))
		dbv1.RegisterRoundAdminServiceServer(g, roundadmin.New(db, gen, log))
		dbv1.RegisterTicketServiceServer(g, tickets.New(db, log))
		dbv1.RegisterBetoutServiceServer(g, betout.New(db, gen, log))
		dbv1.RegisterSettingsServiceServer(g, settings.New(db, gen, log))
		mem := members.New(db, box, gen, log)
		dbv1.RegisterMemberServiceServer(g, mem)
		dbv1.RegisterStaffServiceServer(g, members.NewStaff(mem))
		dbv1.RegisterAgentServiceServer(g, members.NewAgent(mem))
		dbv1.RegisterCreditServiceServer(g, credit.New(db, gen, log))
		dbv1.RegisterMasterServiceServer(g, master.New(db, box, gen, log))
		dbv1.RegisterDealerAdminServiceServer(g, dealers.New(db, box, gen, log))
	}
}

func pendingMigrations(ctx context.Context, db *sql.DB) ([]int, error) {
	r, err := ezcutdb.NewRunner(db, nil)
	if err != nil {
		return nil, err
	}
	applied, err := r.Status(ctx)
	if err != nil {
		return nil, err
	}
	done := map[int]bool{}
	for _, a := range applied {
		done[a.Version] = true
	}
	var pending []int
	for _, m := range r.Migrations {
		if !done[m.Version] {
			pending = append(pending, m.Version)
		}
	}
	return pending, nil
}

func runMigrate(args []string) int {
	cmd := "status"
	if len(args) > 0 {
		cmd = args[0]
	}
	if cmd != "status" && cmd != "up" {
		usage()
		return 2
	}
	ctx := context.Background()
	db, err := openDB(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer db.Close()
	r, err := ezcutdb.NewRunner(db, func(msg string, kv ...any) { fmt.Println(append([]any{msg}, kv...)...) })
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if cmd == "up" {
		ran, err := r.Up(ctx)
		if len(ran) == 0 && err == nil {
			fmt.Println("ไม่มีขั้นที่ต้องรัน")
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			if errors.Is(err, migrate.ErrPrecondition) {
				return 3
			}
			return 1
		}
	}
	applied, err := r.Status(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	done := map[int]migrate.Applied{}
	for _, a := range applied {
		done[a.Version] = a
	}
	for _, m := range r.Migrations {
		a, ok := done[m.Version]
		switch {
		case !ok:
			fmt.Printf("%04d_%-24s ยังไม่ได้รัน\n", m.Version, m.Name)
		case a.Baseline:
			fmt.Printf("%04d_%-24s ถือว่าผ่าน (ย้ายข้อมูลมาแล้ว) %s\n", m.Version, m.Name, a.AppliedAt.Format("2006-01-02 15:04"))
		default:
			fmt.Printf("%04d_%-24s รันแล้ว %s\n", m.Version, m.Name, a.AppliedAt.Format("2006-01-02 15:04"))
		}
	}
	return 0
}

func runPasswords(args []string) int {
	if len(args) == 0 || args[0] != "convert" {
		usage()
		return 2
	}
	fs := flag.NewFlagSet("passwords convert", flag.ExitOnError)
	keyFile := fs.String("rsa-key", "", "ไฟล์ private key RSA ของระบบเดิม (PEM)")
	apply := fs.Bool("apply", false, "เขียนลง DB (ไม่ใส่ = ลองแปลงทุกแถวโดยไม่เขียน)")
	clearFailed := fs.Bool("clear-failed", false, "แถวที่ถอดค่าเดิมไม่ได้ให้ล้างรหัสผ่าน (ต้องตั้งใหม่)")
	_ = fs.Parse(args[1:])
	if *keyFile == "" {
		fmt.Fprintln(os.Stderr, "ต้องระบุ -rsa-key")
		return 2
	}
	pem, err := os.ReadFile(*keyFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, "อ่านไฟล์ key ไม่ได้:", err)
		return 1
	}
	key, err := secret.ParseLegacyRSAKey(pem)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	box, err := secret.NewBox(os.Getenv("EZCUT_DB_PASSWORD_KEY"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	ctx := context.Background()
	db, err := openDB(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer db.Close()

	results, err := passwords.Convert(ctx, db, key, box, passwords.Options{Apply: *apply, ClearFailed: *clearFailed})
	mode := "ลอง (ไม่เขียน)"
	if *apply {
		mode = "เขียนแล้ว"
	}
	for _, r := range results {
		fmt.Printf("%-8s rsa %d แถว, แปลงได้ %d (%s), ถอดไม่ได้ %d\n", r.Table, r.Legacy, r.Converted, mode, len(r.FailedIDs))
		if n := len(r.FailedIDs); n > 0 {
			show := r.FailedIDs
			if n > 20 {
				show = show[:20]
			}
			fmt.Printf("         id ที่ถอดไม่ได้: %v%s\n", show, map[bool]string{true: " ...", false: ""}[n > 20])
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if *apply {
		fmt.Println("เสร็จแล้ว ต่อด้วย ezcut-db migrate up เพื่อลบคอลัมน์ password_scheme")
	}
	return 0
}

// runKeygen สร้าง key เข้ารหัสรหัสผ่าน -write เขียนลงไฟล์โดยไม่แสดงบนจอ (ไม่ทับ key เดิม: key หาย = ถอดรหัสผ่านไม่ได้อีก)
func runKeygen(args []string) int {
	fs := flag.NewFlagSet("keygen", flag.ExitOnError)
	write := fs.String("write", "", "เขียนต่อท้ายไฟล์นี้ (เช่น .env) แทนการแสดงบนจอ")
	_ = fs.Parse(args)
	line := "EZCUT_DB_PASSWORD_KEY=" + secret.GenerateKey()
	if *write == "" {
		fmt.Println(line)
		return 0
	}
	if b, err := os.ReadFile(*write); err == nil && strings.Contains(string(b), "EZCUT_DB_PASSWORD_KEY=") {
		fmt.Fprintln(os.Stderr, *write+" มี EZCUT_DB_PASSWORD_KEY อยู่แล้ว ไม่เขียนทับ")
		return 1
	}
	f, err := os.OpenFile(*write, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer f.Close()
	if _, err := fmt.Fprintf(f, "\n# key เข้ารหัสรหัสผ่าน (สำรองไว้ที่ปลอดภัย หายแล้วถอดรหัสผ่านไม่ได้อีก)\n%s\n", line); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Println("เขียน EZCUT_DB_PASSWORD_KEY ลง " + *write + " แล้ว")
	return 0
}

// runDevseed ฐานข้อมูลสำหรับทดสอบทั้งสาย ข้อมูลสมมุติเท่านั้น (ดู internal/devseed)
func runDevseed() int {
	box, err := secret.NewBox(os.Getenv("EZCUT_DB_PASSWORD_KEY"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if err := devseed.Run(context.Background(), envOr("EZCUT_DB_DSN", defaultDSN), box); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Println("สร้างฐานข้อมูลทดสอบแล้ว: เว็บ demo / demo, A001, M001, M002, S00101, เว็บปลายทาง webb / webb, B001, master MASTER รหัสผ่าน " + devseed.Password)
	return 0
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// loadDotEnv อ่าน KEY=VALUE จากไฟล์ ค่าที่ตั้งใน env อยู่แล้วไม่ถูกทับ
func loadDotEnv(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		value = strings.Trim(strings.TrimSpace(value), `"'`)
		if _, exists := os.LookupEnv(key); !exists {
			os.Setenv(key, value)
		}
	}
}
