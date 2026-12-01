// Package dealers หน้าเจ้ามือแทงออก (ezcut.db.v1.DealerAdminService)
//
// ระบบเดิม betout_dealer / betout_dealer_manage / saveBetoutDealer / findBetoutDealerOwner / removeBetoutDealerByID
// (อ่านล่าสุด 1 ธ.ค. 2569 สรุปใน docs/legacy_notes.md) ต่างจากเดิม: ไม่เก็บรหัสผ่านปลายทาง (ตรวจตอนผูกแล้วผูกด้วย target_user_id),
// จำกัดเว็บทุกคำสั่ง (เดิมบันทึกทับเจ้ามือของเว็บอื่นได้), ลบ = ซ่อน
package dealers

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	dbv1 "github.com/Roger-Rogue/ezcut-db/gen/ezcut/db/v1"
	"github.com/Roger-Rogue/ezcut-db/internal/access"
	"github.com/Roger-Rogue/ezcut-db/internal/ids"
	"github.com/Roger-Rogue/ezcut-db/internal/money"
	"github.com/Roger-Rogue/ezcut-db/internal/secret"
	"github.com/Roger-Rogue/ezcut-db/internal/settings"
	"github.com/Roger-Rogue/ezcut-db/internal/store"
)

// Perm สิทธิ์พนักงานของหน้าเจ้ามือแทงออก (menus.code betout_dealer)
const Perm = "betout_dealer"

var (
	errInternal = status.Error(codes.Internal, "ระบบมีปัญหา!! โปรดกลับมาใช้อีกครั้งภายหลัง")
	errNotFound = status.Error(codes.NotFound, "ไม่พบเจ้ามือแทงออกนี้")
	errNoOwner  = status.Error(codes.FailedPrecondition, "ไม่มีเจ้ามือในระบบ")
	errBadLogin = status.Error(codes.FailedPrecondition, "รหัสผู้ใช้หรือรหัสผ่านไม่ถูกต้อง")
)

func invalid(msg string) error { return status.Error(codes.InvalidArgument, msg) }

// Service บริการหน้าเจ้ามือแทงออก
type Service struct {
	dbv1.UnimplementedDealerAdminServiceServer
	db  *sql.DB
	box *secret.Box
	ids *ids.Generator
	log *slog.Logger
	now func() time.Time
}

// New สร้างบริการ
func New(db *sql.DB, box *secret.Box, gen *ids.Generator, log *slog.Logger) *Service {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{db: db, box: box, ids: gen, log: log, now: func() time.Time { return time.Now().In(store.Bangkok) }}
}

func (s *Service) fail(op string, err error) error {
	if _, ok := status.FromError(err); ok {
		return err
	}
	s.log.Error("dealers", "op", op, "error", err.Error())
	return errInternal
}

const dealerCols = `d.id, d.kind = 'in_system', COALESCE(tow.name, d.name), IFNULL(tow.code, ''), IFNULL(d.web_address, ''), IFNULL(tu.code, ''),
	IFNULL(d.remark, ''), d.current_rate_set_id`

const dealerFrom = ` FROM dealers d LEFT JOIN owners tow ON tow.id = d.target_owner_id LEFT JOIN users tu ON tu.id = d.target_user_id`

func scanDealer(row interface{ Scan(...any) error }) (*dbv1.ManagedDealer, sql.NullInt64, error) {
	d := &dbv1.ManagedDealer{}
	var set sql.NullInt64
	err := row.Scan(&d.Id, &d.InSystem, &d.Name, &d.OwnerCode, &d.WebAddress, &d.UserCode, &d.Remark, &set)
	return d, set, err
}

// ListManagedDealers เจ้ามือแทงออกของเว็บ เรียงตามลำดับที่เพิ่ม (เหมือนเดิม)
func (s *Service) ListManagedDealers(ctx context.Context, req *dbv1.ListManagedDealersRequest) (*dbv1.ListManagedDealersResponse, error) {
	c := req.GetCaller()
	if err := access.Admin(c, Perm); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+dealerCols+dealerFrom+` WHERE d.owner_id = ? AND d.deleted_at IS NULL ORDER BY d.id`, c.GetOwnerId())
	if err != nil {
		return nil, s.fail("list", err)
	}
	defer rows.Close()
	res := &dbv1.ListManagedDealersResponse{}
	for rows.Next() {
		d, _, err := scanDealer(rows)
		if err != nil {
			return nil, s.fail("list.scan", err)
		}
		res.Dealers = append(res.Dealers, d)
	}
	if err := rows.Err(); err != nil {
		return nil, s.fail("list.rows", err)
	}
	return res, nil
}

// GetManagedDealer เจ้ามือ 1 รายพร้อมราคา
func (s *Service) GetManagedDealer(ctx context.Context, req *dbv1.GetManagedDealerRequest) (*dbv1.GetManagedDealerResponse, error) {
	c := req.GetCaller()
	if err := access.Admin(c, Perm); err != nil {
		return nil, err
	}
	d, set, err := scanDealer(s.db.QueryRowContext(ctx, `SELECT `+dealerCols+dealerFrom+` WHERE d.id = ? AND d.owner_id = ? AND d.deleted_at IS NULL`,
		req.GetId(), c.GetOwnerId()))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNotFound
	}
	if err != nil {
		return nil, s.fail("get", err)
	}
	rates, err := settings.LoadRates(ctx, s.db, set)
	if err != nil {
		return nil, s.fail("get.rates", err)
	}
	return &dbv1.GetManagedDealerResponse{Dealer: d, Rates: rates}, nil
}

// findOwner เว็บเจ้ามือในระบบที่ชื่อตรงทุกตัวอักษร เปิดใช้งาน ไม่ใช่เว็บตัวเอง
func (s *Service) findOwner(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, self uint64, name string) (uint64, string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return 0, "", nil
	}
	rows, err := q.QueryContext(ctx, `SELECT id, code, name FROM owners WHERE name = ? AND is_active = 1 AND deleted_at IS NULL AND id <> ?`, name, self)
	if err != nil {
		return 0, "", err
	}
	defer rows.Close()
	for rows.Next() {
		var id uint64
		var code, n string
		if err := rows.Scan(&id, &code, &n); err != nil {
			return 0, "", err
		}
		if n == name { // collation ไม่สนตัวพิมพ์ ระบบเดิมเทียบตรงทุกตัวอักษร
			return id, code, nil
		}
	}
	return 0, "", rows.Err()
}

// FindDealerOwner ค้นเว็บเจ้ามือในระบบจากชื่อ
func (s *Service) FindDealerOwner(ctx context.Context, req *dbv1.FindDealerOwnerRequest) (*dbv1.FindDealerOwnerResponse, error) {
	c := req.GetCaller()
	if err := access.Admin(c, Perm); err != nil {
		return nil, err
	}
	id, code, err := s.findOwner(ctx, s.db, c.GetOwnerId(), req.GetName())
	if err != nil {
		return nil, s.fail("find", err)
	}
	return &dbv1.FindDealerOwnerResponse{Found: id != 0, OwnerCode: code}, nil
}

// verifyTarget บัญชีปลายทางในเว็บเจ้ามือนั้น เปิดใช้งาน และรหัสผ่านถูก (ไม่เก็บรหัสผ่าน ไม่ลง log)
func (s *Service) verifyTarget(ctx context.Context, tx *sql.Tx, ownerID uint64, code, password string) (uint64, error) {
	var id uint64
	var enc sql.NullString
	var active bool
	err := tx.QueryRowContext(ctx, `SELECT id, password_enc, is_active FROM users WHERE owner_id = ? AND active_code = ?`, ownerID, strings.TrimSpace(code)).
		Scan(&id, &enc, &active)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, errBadLogin
	}
	if err != nil {
		return 0, err
	}
	if !enc.Valid || !active {
		return 0, errBadLogin
	}
	pw, err := s.box.Open(enc.String, secret.AAD("users", id))
	if err != nil || pw != password {
		return 0, errBadLogin
	}
	return id, nil
}

// SaveDealer เพิ่ม / แก้ไขเจ้ามือและราคา
func (s *Service) SaveDealer(ctx context.Context, req *dbv1.SaveDealerRequest) (*dbv1.SaveDealerResponse, error) {
	c := req.GetCaller()
	if err := access.Admin(c, Perm); err != nil {
		return nil, err
	}
	rates, err := settings.ParseRates(req.GetRates())
	if err != nil {
		return nil, err
	}
	name, web, remark := strings.TrimSpace(req.GetName()), strings.TrimSpace(req.GetWebAddress()), strings.TrimSpace(req.GetRemark())
	switch {
	case name == "" || len([]rune(name)) > 100:
		return nil, invalid("กรุณากรอกชื่อเจ้ามือ")
	case len(web) > 255:
		return nil, invalid("เว็บไซต์ยาวเกินไป")
	case len([]rune(remark)) > 400:
		return nil, invalid("หมายเหตุยาวเกินไป")
	}
	now := s.now()
	id := req.GetId()
	err = store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		var oldTargetOwner, oldTargetUser sql.NullInt64
		var oldUserCode string
		if id != 0 {
			err := tx.QueryRowContext(ctx, `SELECT d.target_owner_id, d.target_user_id, IFNULL(tu.code, '') FROM dealers d LEFT JOIN users tu ON tu.id = d.target_user_id
				WHERE d.id = ? AND d.owner_id = ? AND d.deleted_at IS NULL FOR UPDATE`, id, c.GetOwnerId()).Scan(&oldTargetOwner, &oldTargetUser, &oldUserCode)
			if errors.Is(err, sql.ErrNoRows) {
				return errNotFound
			}
			if err != nil {
				return err
			}
		}
		kind, dname, dweb := "external", name, nullable(web)
		var targetOwner, targetUser any
		if req.GetInSystem() {
			ownerID, _, err := s.findOwner(ctx, tx, c.GetOwnerId(), name)
			if err != nil {
				return err
			}
			if ownerID == 0 {
				return errNoOwner
			}
			kind, dname, dweb, targetOwner = "in_system", "", nil, ownerID
			sameTarget := oldTargetOwner.Valid && uint64(oldTargetOwner.Int64) == ownerID && strings.EqualFold(oldUserCode, strings.TrimSpace(req.GetUserCode()))
			if sameTarget && req.GetPassword() == "" {
				targetUser = oldTargetUser.Int64 // แก้อย่างอื่น ไม่ต้องยืนยันบัญชีปลายทางซ้ำ
			} else {
				uid, err := s.verifyTarget(ctx, tx, ownerID, req.GetUserCode(), req.GetPassword())
				if err != nil {
					return err
				}
				targetUser = uid
			}
		}
		if id == 0 {
			id = s.ids.Next()
			if _, err := tx.ExecContext(ctx, `INSERT INTO dealers (id, owner_id, kind, name, web_address, target_owner_id, target_user_id, remark, created_at, created_by_user_id)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, id, c.GetOwnerId(), kind, dname, dweb, targetOwner, targetUser, nullable(remark), now, c.GetId()); err != nil {
				return err
			}
		} else if _, err := tx.ExecContext(ctx, `UPDATE dealers SET kind = ?, name = ?, web_address = ?, target_owner_id = ?, target_user_id = ?, remark = ?, updated_at = ?
			WHERE id = ?`, kind, dname, dweb, targetOwner, targetUser, nullable(remark), now, id); err != nil {
			return err
		}
		// ราคาเจ้ามือชุดใหม่ (ระบบเดิม bpr_group_number ymdHis ชนกันได้)
		setID := s.ids.Next()
		if _, err := tx.ExecContext(ctx, `INSERT INTO rate_sets (id, owner_id, dealer_id, created_at, created_by_user_id) VALUES (?, ?, ?, ?, ?)`,
			setID, c.GetOwnerId(), id, now, c.GetId()); err != nil {
			return err
		}
		args := make([]any, 0, 40)
		for bt := uint8(1); bt <= 10; bt++ {
			r := rates[bt]
			args = append(args, setID, bt, money.Format(r.Pay), money.Format(r.Discount))
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO rate_set_items (rate_set_id, bet_type_id, pay_rate, discount_pct) VALUES `+
			strings.Repeat(",(?,?,?,?)", 10)[1:], args...); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE dealers SET current_rate_set_id = ? WHERE id = ?`, setID, id)
		return err
	})
	if err != nil {
		return nil, s.fail("save", err)
	}
	return &dbv1.SaveDealerResponse{Id: id}, nil
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// DeleteDealer ซ่อนเจ้ามือ (โพยแทงออกที่ส่งไปแล้วยังอ้างได้)
func (s *Service) DeleteDealer(ctx context.Context, req *dbv1.DeleteDealerRequest) (*dbv1.DeleteDealerResponse, error) {
	c := req.GetCaller()
	if err := access.Admin(c, Perm); err != nil {
		return nil, err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE dealers SET deleted_at = ? WHERE id = ? AND owner_id = ? AND deleted_at IS NULL`, s.now(), req.GetId(), c.GetOwnerId())
	if err != nil {
		return nil, s.fail("delete", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, errNotFound
	}
	return &dbv1.DeleteDealerResponse{}, nil
}
