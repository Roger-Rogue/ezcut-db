package members

import (
	"context"
	"database/sql"
	"errors"
	"regexp"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	dbv1 "github.com/Roger-Rogue/ezcut-db/gen/ezcut/db/v1"
	"github.com/Roger-Rogue/ezcut-db/internal/access"
)

// Agent แท็บสมาชิกย่อยของเมนูเอเย่นต์ (ezcut.db.v1.AgentService) ใช้โค้ดจัดการบัญชีชุดเดียวกับสมาชิก
// ขอบเขต = สมาชิกย่อย (S) ที่ parent_id เป็นผู้เรียก
type Agent struct {
	dbv1.UnimplementedAgentServiceServer
	s *Service
}

// NewAgent สร้างบริการเอเย่นต์จากบริการสมาชิก
func NewAgent(s *Service) *Agent { return &Agent{s: s} }

var suffixRe = regexp.MustCompile(`^[0-9]{2}$`)

// prefix ตัวขึ้นต้นรหัสสมาชิกย่อย = S + รหัสเอเย่นต์ตัดตัวแรก (ระบบเดิม substr(user_code, 1))
func (a *Agent) prefix(ctx context.Context, c *dbv1.Caller) (string, error) {
	if err := agentScope.allow(c); err != nil {
		return "", err
	}
	var code string
	err := a.s.db.QueryRowContext(ctx, `SELECT code FROM users WHERE id = ? AND owner_id = ? AND deleted_at IS NULL`, c.GetId(), c.GetOwnerId()).Scan(&code)
	if errors.Is(err, sql.ErrNoRows) {
		return "", access.ErrDenied
	}
	if err != nil {
		return "", err
	}
	if len(code) < 2 {
		return "", status.Error(codes.FailedPrecondition, "รหัสเอเย่นต์สั้นเกินไป สร้างสมาชิกย่อยไม่ได้")
	}
	return "S" + code[1:], nil
}

// ListSubMembers สมาชิกย่อยของเอเย่นต์ (รวมที่ปิดใช้งาน) เรียงรหัส
func (a *Agent) ListSubMembers(ctx context.Context, req *dbv1.ListSubMembersRequest) (*dbv1.ListSubMembersResponse, error) {
	rows, err := a.s.list(ctx, agentScope, req.GetCaller(), "", "")
	if err != nil {
		return nil, err
	}
	return &dbv1.ListSubMembersResponse{Rows: rows}, nil
}

// GetSubCodePrefix ตัวขึ้นต้นรหัสสมาชิกย่อย
func (a *Agent) GetSubCodePrefix(ctx context.Context, req *dbv1.GetSubCodePrefixRequest) (*dbv1.GetSubCodePrefixResponse, error) {
	p, err := a.prefix(ctx, req.GetCaller())
	if err != nil {
		return nil, a.s.fail("agent.prefix", err)
	}
	return &dbv1.GetSubCodePrefixResponse{Prefix: p}, nil
}

// SaveSubMember เพิ่ม / แก้ไขสมาชิกย่อย
func (a *Agent) SaveSubMember(ctx context.Context, req *dbv1.SaveSubMemberRequest) (*dbv1.SaveSubMemberResponse, error) {
	c := req.GetCaller()
	acc := account{id: req.GetId(), name: req.GetName(), pw: req.GetPassword(), remark: req.GetRemark(), active: req.GetActive(), autoAccept: req.GetAutoAccept()}
	if acc.id == 0 {
		if !suffixRe.MatchString(req.GetCodeSuffix()) {
			return nil, invalid("รหัสสมาชิกย่อยต้องเป็นตัวเลข 2 หลัก (00-99)")
		}
		p, err := a.prefix(ctx, c)
		if err != nil {
			return nil, a.s.fail("agent.prefix", err)
		}
		acc.code = p + req.GetCodeSuffix()
	}
	id, err := a.s.save(ctx, agentScope, c, acc)
	if err != nil {
		return nil, err
	}
	d, err := a.s.get(ctx, agentScope, c, id)
	if err != nil {
		return nil, err
	}
	return &dbv1.SaveSubMemberResponse{Row: d.GetRow()}, nil
}

// DeleteSubMember ปิดและซ่อนสมาชิกย่อย
func (a *Agent) DeleteSubMember(ctx context.Context, req *dbv1.DeleteSubMemberRequest) (*dbv1.DeleteSubMemberResponse, error) {
	if err := a.s.del(ctx, agentScope, req.GetCaller(), req.GetId()); err != nil {
		return nil, err
	}
	return &dbv1.DeleteSubMemberResponse{}, nil
}

// UnlockSubMember ปลดล็อกการเข้าสู่ระบบของสมาชิกย่อย
func (a *Agent) UnlockSubMember(ctx context.Context, req *dbv1.UnlockSubMemberRequest) (*dbv1.UnlockSubMemberResponse, error) {
	if err := a.s.unlock(ctx, agentScope, req.GetCaller(), req.GetId()); err != nil {
		return nil, err
	}
	return &dbv1.UnlockSubMemberResponse{}, nil
}
