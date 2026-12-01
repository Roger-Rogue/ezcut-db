// Package auth ล็อกอินและ session (ezcut.db.v1.AuthService)
//
// กติกาตามระบบเดิม (LoginController, CustomAuthMiddleware, saveChangePassword อ่านล่าสุด 29 พ.ย. 2569 commit 0675e12):
//   - หาเว็บจากรหัสเจ้ามือ เว็บที่ปิดหรือถูกลบเข้าไม่ได้ (ระบบเดิมไม่สร้างหน้าล็อกอินให้)
//   - ใส่รหัสผิดครบ owner_settings.login_fail_limit ครั้ง (ไม่ได้ตั้งหรือ ≤ 0 = 5) ล็อกจนแอดมินปลด เช็กก่อนรหัสผ่าน
//   - เจ้าของปิดการใช้งานของสมาชิก: สมาชิก/สมาชิกย่อยเข้าไม่ได้ เจ้าของและพนักงานเข้าได้
//   - ผู้ใช้ถูกระงับ: แจ้งว่าถูกระงับ (ระบบเดิมแจ้งแม้รหัสผ่านผิด และไม่นับว่าใส่ผิด)
//   - พนักงานที่ยังไม่มีสิทธิ์สักหน้าเข้าไม่ได้, เจ้าของปิดรับชั่วคราวอยู่: ทุกคนยกเว้นเจ้าของเข้าไม่ได้และถูกพาออก
//   - 1 คน 1 session: ล็อกอินใหม่แล้ว session เดิมหลุด ยกเว้นเว็บทดสอบ; master มีหลาย session ได้
//   - session ต่ออายุทุกครั้งที่ใช้ (ไม่ได้ใช้เกิน Idle = หมดอายุ)
//   - เปลี่ยนรหัสผ่าน: ต้องใส่รหัสเก่าถูก แล้ว session อื่นของคนนี้หลุด
//
// ต่างจากระบบเดิม (แก้บั๊ก): เทียบรหัสผ่านตรงทุกตัวอักษร (เดิม == ของ PHP), นับรหัสผิดแบบ atomic,
// ล็อกอินพร้อมกันสองเครื่องเรียงกันด้วย row lock ไม่มี session หลุดรอด, DB เก็บแค่ SHA-256 ของ token
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"log/slog"
	"net"
	"strings"
	"time"
	"unicode/utf8"

	dbv1 "github.com/Roger-Rogue/ezcut-db/gen/ezcut/db/v1"
	"github.com/Roger-Rogue/ezcut-db/internal/roles"
	"github.com/Roger-Rogue/ezcut-db/internal/secret"
	"github.com/Roger-Rogue/ezcut-db/internal/store"
)

// Config ค่าตั้งของ session
type Config struct {
	// Idle ไม่ได้ใช้งานเกินนี้ session หมดอายุ (ค่าเริ่มต้น 2 ชั่วโมง = อายุ session ของ Laravel ระบบเดิม)
	Idle time.Duration
	// TouchEvery เขียนเวลาใช้งานล่าสุดลง DB ไม่ถี่กว่านี้ (ลดการเขียนตอนตรวจ session บ่อย ๆ)
	TouchEvery time.Duration
}

// DefaultLoginFailLimit ใช้เมื่อเจ้าของไม่ได้ตั้งหรือตั้ง ≤ 0 (เท่าแม่แบบของระบบเดิม)
const DefaultLoginFailLimit = 5

const (
	maxCodeRunes     = 30
	maxUserAgentRune = 300
)

// Service บริการล็อกอิน
type Service struct {
	dbv1.UnimplementedAuthServiceServer
	db  *sql.DB
	box *secret.Box
	cfg Config
	log *slog.Logger
	now func() time.Time
}

// New สร้างบริการ
func New(db *sql.DB, box *secret.Box, cfg Config, log *slog.Logger) *Service {
	if cfg.Idle <= 0 {
		cfg.Idle = 2 * time.Hour
	}
	if cfg.TouchEvery <= 0 {
		cfg.TouchEvery = time.Minute
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{db: db, box: box, cfg: cfg, log: log, now: func() time.Time { return time.Now().In(store.Bangkok) }}
}

// ------------------------------------------------------------------ token

func newToken() (token string, hash []byte) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	token = base64.RawURLEncoding.EncodeToString(b)
	return token, hashToken(token)
}

func hashToken(token string) []byte {
	h := sha256.Sum256([]byte(token))
	return h[:]
}

// ------------------------------------------------------------------ helpers

func cleanCode(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", errMissing
	}
	if utf8.RuneCountInString(s) > maxCodeRunes {
		return "", errTooLong
	}
	return s, nil
}

func checkPassword(p string) error {
	if p == "" {
		return errMissing
	}
	if len(p) > secret.MaxPasswordBytes {
		return errTooLong
	}
	return nil
}

func clientIP(c *dbv1.ClientInfo) sql.NullString {
	ip := net.ParseIP(strings.TrimSpace(c.GetIp()))
	if ip == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: ip.String(), Valid: true}
}

func clientUA(c *dbv1.ClientInfo) sql.NullString {
	ua := strings.ToValidUTF8(c.GetUserAgent(), "")
	if ua == "" {
		return sql.NullString{}
	}
	if r := []rune(ua); len(r) > maxUserAgentRune {
		ua = string(r[:maxUserAgentRune])
	}
	return sql.NullString{String: ua, Valid: true}
}

// internal log เหตุผลแล้วคืนข้อความกลาง (ห้ามมีรหัสผ่านใน err)
func (s *Service) internal(op string, err error) error {
	s.log.Error("auth", "op", op, "error", err.Error())
	return errInternal
}

type owner struct {
	id, siteID     uint64
	code, name     string
	isTest         bool
	credit         string
	failLimit      int
	membersEnabled bool
}

func (s *Service) findOwner(ctx context.Context, code string) (*owner, error) {
	var o owner
	err := s.db.QueryRowContext(ctx, `
		SELECT o.id, o.site_id, o.code, o.name, o.is_test, o.credit_balance,
		       IFNULL(st.login_fail_limit, 0), IFNULL(st.members_enabled, 1)
		FROM owners o LEFT JOIN owner_settings st ON st.owner_id = o.id
		WHERE o.active_code = ? AND o.is_active = 1`, code).
		Scan(&o.id, &o.siteID, &o.code, &o.name, &o.isTest, &o.credit, &o.failLimit, &o.membersEnabled)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errOwnerNotFound
	}
	if err != nil {
		return nil, s.internal("findOwner", err)
	}
	if o.failLimit <= 0 {
		o.failLimit = DefaultLoginFailLimit
	}
	return &o, nil
}

// tempClosed เจ้าของกดปิดรับชั่วคราวอยู่ไหม: มีผลเฉพาะงวดปัจจุบันที่ยังเปิดรับ (ถึงเวลาปิดอัตโนมัติแล้วถือว่าไม่เปิดรับ)
func (s *Service) tempClosed(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, ownerID uint64) (bool, error) {
	var status string
	var temp, autoClose bool
	var closeAt time.Time
	err := q.QueryRowContext(ctx, `
		SELECT r.status, r.is_temp_closed, r.auto_close, r.close_at
		FROM owners o JOIN rounds r ON r.id = o.current_round_id WHERE o.id = ?`, ownerID).
		Scan(&status, &temp, &autoClose, &closeAt)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if autoClose && !s.now().Before(closeAt) {
		return false, nil
	}
	return status == "open" && temp, nil
}

func (s *Service) permissions(ctx context.Context, userID uint64) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT menu_code FROM staff_permissions WHERE user_id = ? ORDER BY menu_code`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Service) hasSubMembers(ctx context.Context, userID uint64) (bool, error) {
	var ok bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE parent_id = ? AND deleted_at IS NULL)`, userID).Scan(&ok)
	return ok, err
}

// userActor ประกอบตัวตนของผู้ใช้เว็บเจ้ามือ
func (s *Service) userActor(ctx context.Context, o *owner, id uint64, role, code, name string) (*dbv1.Actor, error) {
	a := &dbv1.Actor{
		Role: roles.Proto(role), Id: id, Code: code, Name: name,
		OwnerId: o.id, OwnerCode: o.code, OwnerName: o.name, SiteId: o.siteID, IsTest: o.isTest,
	}
	switch role {
	case roles.Owner:
		a.Permissions = []string{"*"}
		a.Credit = o.credit
	case roles.Staff:
		perms, err := s.permissions(ctx, id)
		if err != nil {
			return nil, err
		}
		a.Permissions = perms
		a.Credit = o.credit
	case roles.Member:
		has, err := s.hasSubMembers(ctx, id)
		if err != nil {
			return nil, err
		}
		a.HasSubMembers = has
	}
	return a, nil
}

// ------------------------------------------------------------------ Login

// Login ผู้ใช้ของเว็บเจ้ามือ
func (s *Service) Login(ctx context.Context, req *dbv1.LoginRequest) (*dbv1.LoginResponse, error) {
	ownerCode, err := cleanCode(req.GetOwnerCode())
	if err != nil {
		return nil, errOwnerNotFound
	}
	userCode, err := cleanCode(req.GetUserCode())
	if err != nil {
		return nil, err
	}
	if err := checkPassword(req.GetPassword()); err != nil {
		return nil, err
	}
	o, err := s.findOwner(ctx, ownerCode)
	if err != nil {
		return nil, err
	}

	var (
		id               uint64
		role, code, name string
		enc              sql.NullString
		active           bool
		failCount        int
	)
	err = s.db.QueryRowContext(ctx, `
		SELECT id, role, code, name, password_enc, is_active, login_fail_count
		FROM users WHERE owner_id = ? AND active_code = ?`, o.id, userCode).
		Scan(&id, &role, &code, &name, &enc, &active, &failCount)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errInvalid
	}
	if err != nil {
		return nil, s.internal("login.user", err)
	}
	if failCount >= o.failLimit {
		return nil, errLockedOut
	}
	if !o.membersEnabled && roles.IsMember(role) {
		return nil, errMembersOff
	}

	ok := false
	if enc.Valid {
		plain, err := s.box.Open(enc.String, secret.AAD("users", id))
		if err != nil {
			// key ไม่ตรงหรือค่าเสีย: เป็นปัญหาของระบบ ไม่นับว่าผู้ใช้ใส่ผิด
			return nil, s.internal("login.decrypt", errors.New("ถอด password_enc ไม่ได้ user "+code))
		}
		ok = secret.Equal(plain, req.GetPassword())
	}
	if !active {
		return nil, errSuspended
	}
	now := s.now()
	if !ok {
		if _, err := s.db.ExecContext(ctx,
			`UPDATE users SET login_fail_count = login_fail_count + 1, last_login_fail_at = ? WHERE id = ?`, now, id); err != nil {
			return nil, s.internal("login.fail", err)
		}
		return nil, errInvalid
	}

	if role == roles.Staff {
		perms, err := s.permissions(ctx, id)
		if err != nil {
			return nil, s.internal("login.perms", err)
		}
		if len(perms) == 0 {
			return nil, errNoPermission
		}
	}
	if role != roles.Owner {
		closed, err := s.tempClosed(ctx, s.db, o.id)
		if err != nil {
			return nil, s.internal("login.tempClosed", err)
		}
		if closed {
			return nil, errTempClosed
		}
	}

	token, hash := newToken()
	expires := now.Add(s.cfg.Idle)
	err = store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		// ล็อกแถวผู้ใช้ ล็อกอินพร้อมกันหลายเครื่องจึงทำทีละคำขอ session เก่าหลุดครบ
		if _, err := tx.ExecContext(ctx, `SELECT id FROM users WHERE id = ? FOR UPDATE`, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE users SET last_login_at = ?, last_login_ip = ?, login_fail_count = 0 WHERE id = ?`,
			now, clientIP(req.GetClient()), id); err != nil {
			return err
		}
		if !o.isTest {
			if _, err := tx.ExecContext(ctx,
				`UPDATE auth_sessions SET revoked_at = ? WHERE user_id = ? AND revoked_at IS NULL`, now, id); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO auth_sessions (token_hash, site_id, owner_id, user_id, created_at, last_seen_at, expires_at, ip, user_agent)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			hash, o.siteID, o.id, id, now, now, expires, clientIP(req.GetClient()), clientUA(req.GetClient()))
		return err
	})
	if err != nil {
		return nil, s.internal("login.session", err)
	}
	actor, err := s.userActor(ctx, o, id, role, code, name)
	if err != nil {
		return nil, s.internal("login.actor", err)
	}
	return &dbv1.LoginResponse{Token: token, Actor: actor, ExpiresAtMs: expires.UnixMilli()}, nil
}

// ------------------------------------------------------------------ MasterLogin

// MasterLogin ผู้ดูแลระบบ
func (s *Service) MasterLogin(ctx context.Context, req *dbv1.MasterLoginRequest) (*dbv1.MasterLoginResponse, error) {
	code, err := cleanCode(req.GetCode())
	if err != nil {
		return nil, err
	}
	if err := checkPassword(req.GetPassword()); err != nil {
		return nil, err
	}
	var (
		id     uint64
		name   string
		enc    sql.NullString
		active bool
	)
	err = s.db.QueryRowContext(ctx, `SELECT id, code, name, password_enc, is_active FROM masters WHERE active_code = ?`, code).
		Scan(&id, &code, &name, &enc, &active)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errInvalid
	}
	if err != nil {
		return nil, s.internal("master.find", err)
	}
	ok := false
	if enc.Valid {
		plain, err := s.box.Open(enc.String, secret.AAD("masters", id))
		if err != nil {
			return nil, s.internal("master.decrypt", errors.New("ถอด password_enc ไม่ได้ master "+code))
		}
		ok = secret.Equal(plain, req.GetPassword())
	}
	if !active {
		return nil, errMasterSuspend
	}
	now := s.now()
	if !ok {
		// ระบบเดิมไม่ล็อก master เมื่อใส่ผิด: นับไว้ดูอย่างเดียว
		if _, err := s.db.ExecContext(ctx,
			`UPDATE masters SET login_fail_count = login_fail_count + 1, last_login_fail_at = ? WHERE id = ?`, now, id); err != nil {
			return nil, s.internal("master.fail", err)
		}
		return nil, errInvalid
	}
	token, hash := newToken()
	expires := now.Add(s.cfg.Idle)
	err = store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE masters SET last_login_at = ?, login_fail_count = 0 WHERE id = ?`, now, id); err != nil {
			return err
		}
		// site ของ master: session ต้องมี site_id ใช้เว็บแรก (ระบบเดียวตอนนี้)
		_, err := tx.ExecContext(ctx, `
			INSERT INTO auth_sessions (token_hash, site_id, master_id, created_at, last_seen_at, expires_at, ip, user_agent)
			SELECT ?, MIN(id), ?, ?, ?, ?, ?, ? FROM sites`,
			hash, id, now, now, expires, clientIP(req.GetClient()), clientUA(req.GetClient()))
		return err
	})
	if err != nil {
		return nil, s.internal("master.session", err)
	}
	return &dbv1.MasterLoginResponse{
		Token:       token,
		Actor:       &dbv1.Actor{Role: dbv1.Role_ROLE_MASTER, Id: id, Code: code, Name: name, Permissions: []string{"*"}},
		ExpiresAtMs: expires.UnixMilli(),
	}, nil
}

// ------------------------------------------------------------------ session

type session struct {
	hash     []byte
	ownerID  sql.NullInt64
	userID   sql.NullInt64
	masterID sql.NullInt64
	lastSeen time.Time
	expires  time.Time
	revoked  sql.NullTime
}

func (s *Service) loadSession(ctx context.Context, token string) (*session, error) {
	if token == "" || len(token) > 100 {
		return nil, errSessionInvalid
	}
	ss := session{hash: hashToken(token)}
	err := s.db.QueryRowContext(ctx, `
		SELECT owner_id, user_id, master_id, last_seen_at, expires_at, revoked_at FROM auth_sessions WHERE token_hash = ?`, ss.hash).
		Scan(&ss.ownerID, &ss.userID, &ss.masterID, &ss.lastSeen, &ss.expires, &ss.revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errSessionInvalid
	}
	if err != nil {
		return nil, s.internal("session.load", err)
	}
	if ss.revoked.Valid {
		return nil, errSessionEnded
	}
	if !s.now().Before(ss.expires) {
		return nil, errSessionExpired
	}
	return &ss, nil
}

func (s *Service) revoke(ctx context.Context, hash []byte) {
	if _, err := s.db.ExecContext(ctx, `UPDATE auth_sessions SET revoked_at = ? WHERE token_hash = ? AND revoked_at IS NULL`, s.now(), hash); err != nil {
		s.log.Error("auth", "op", "revoke", "error", err.Error())
	}
}

// actorOf ตัวตนปัจจุบันของ session (อ่านใหม่ทุกครั้ง: ถูกระงับ / ปิดรับชั่วคราว มีผลทันที)
func (s *Service) actorOf(ctx context.Context, ss *session) (*dbv1.Actor, error) {
	if ss.masterID.Valid {
		var (
			id      uint64
			code    string
			name    string
			active  bool
			deleted bool
		)
		err := s.db.QueryRowContext(ctx, `SELECT id, code, name, is_active, deleted_at IS NOT NULL FROM masters WHERE id = ?`, ss.masterID.Int64).
			Scan(&id, &code, &name, &active, &deleted)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && (!active || deleted)) {
			s.revoke(ctx, ss.hash)
			return nil, errSessionUserOff
		}
		if err != nil {
			return nil, s.internal("session.master", err)
		}
		return &dbv1.Actor{Role: dbv1.Role_ROLE_MASTER, Id: id, Code: code, Name: name, Permissions: []string{"*"}}, nil
	}

	var (
		o                owner
		id               uint64
		role, code, name string
		active, deleted  bool
	)
	err := s.db.QueryRowContext(ctx, `
		SELECT u.id, u.role, u.code, u.name, u.is_active, u.deleted_at IS NOT NULL,
		       o.id, o.site_id, o.code, o.name, o.is_test, o.credit_balance
		FROM users u JOIN owners o ON o.id = u.owner_id WHERE u.id = ?`, ss.userID.Int64).
		Scan(&id, &role, &code, &name, &active, &deleted, &o.id, &o.siteID, &o.code, &o.name, &o.isTest, &o.credit)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (!active || deleted)) {
		s.revoke(ctx, ss.hash)
		return nil, errSessionUserOff
	}
	if err != nil {
		return nil, s.internal("session.user", err)
	}
	if role != roles.Owner {
		closed, err := s.tempClosed(ctx, s.db, o.id)
		if err != nil {
			return nil, s.internal("session.tempClosed", err)
		}
		if closed {
			s.revoke(ctx, ss.hash)
			return nil, errTempClosed
		}
	}
	a, err := s.userActor(ctx, &o, id, role, code, name)
	if err != nil {
		return nil, s.internal("session.actor", err)
	}
	return a, nil
}

// CheckSession ตรวจ token แล้วต่ออายุ
func (s *Service) CheckSession(ctx context.Context, req *dbv1.CheckSessionRequest) (*dbv1.CheckSessionResponse, error) {
	ss, err := s.loadSession(ctx, req.GetToken())
	if err != nil {
		return nil, err
	}
	actor, err := s.actorOf(ctx, ss)
	if err != nil {
		return nil, err
	}
	now := s.now()
	expires := ss.expires
	if now.Sub(ss.lastSeen) >= s.cfg.TouchEvery {
		expires = now.Add(s.cfg.Idle)
		if _, err := s.db.ExecContext(ctx,
			`UPDATE auth_sessions SET last_seen_at = ?, expires_at = ? WHERE token_hash = ? AND revoked_at IS NULL`, now, expires, ss.hash); err != nil {
			return nil, s.internal("session.touch", err)
		}
	}
	return &dbv1.CheckSessionResponse{Actor: actor, ExpiresAtMs: expires.UnixMilli()}, nil
}

// Logout ปิด session
func (s *Service) Logout(ctx context.Context, req *dbv1.LogoutRequest) (*dbv1.LogoutResponse, error) {
	if t := req.GetToken(); t != "" && len(t) <= 100 {
		s.revoke(ctx, hashToken(t))
	}
	return &dbv1.LogoutResponse{}, nil
}

// ChangePassword เปลี่ยนรหัสผ่านของตัวเอง
func (s *Service) ChangePassword(ctx context.Context, req *dbv1.ChangePasswordRequest) (*dbv1.ChangePasswordResponse, error) {
	ss, err := s.loadSession(ctx, req.GetToken())
	if err != nil {
		return nil, err
	}
	if _, err := s.actorOf(ctx, ss); err != nil {
		return nil, err
	}
	if req.GetOldPassword() == "" || req.GetNewPassword() == "" {
		return nil, newErr(errMissing.Code, errMissing.Reason, "กรุณากรอกรหัสผ่านเก่าและรหัสผ่านใหม่")
	}
	table, idCol, id := "users", "user_id", uint64(ss.userID.Int64)
	if ss.masterID.Valid {
		table, idCol, id = "masters", "master_id", uint64(ss.masterID.Int64)
	}
	aad := secret.AAD(table, id)
	newEnc, err := s.box.Seal(req.GetNewPassword(), aad)
	if err != nil {
		return nil, newErr(errMissing.Code, errMissing.Reason, "รหัสผ่านใหม่ต้องไม่เกิน 200 ตัวอักษร")
	}
	now := s.now()
	err = store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		var enc sql.NullString
		// ชื่อตาราง/คอลัมน์มาจากค่าคงที่ด้านบน
		if err := tx.QueryRowContext(ctx, `SELECT password_enc FROM `+table+` WHERE id = ? FOR UPDATE`, id).Scan(&enc); err != nil {
			return err
		}
		if !enc.Valid {
			return errWrongPassword
		}
		old, err := s.box.Open(enc.String, aad)
		if err != nil {
			return errors.New("ถอด password_enc ไม่ได้ " + table)
		}
		if !secret.Equal(old, req.GetOldPassword()) {
			return errWrongPassword
		}
		if _, err := tx.ExecContext(ctx, `UPDATE `+table+` SET password_enc = ?, updated_at = ? WHERE id = ?`, newEnc, now, id); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx,
			`UPDATE auth_sessions SET revoked_at = ? WHERE `+idCol+` = ? AND revoked_at IS NULL AND token_hash <> ?`, now, id, ss.hash)
		return err
	})
	var ae *Error
	if errors.As(err, &ae) {
		return nil, ae
	}
	if err != nil {
		return nil, s.internal("changePassword", err)
	}
	return &dbv1.ChangePasswordResponse{}, nil
}
