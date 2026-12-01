package auth

import (
	"strings"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	dbv1 "github.com/Roger-Rogue/ezcut-db/gen/ezcut/db/v1"
)

// Domain ค่า domain ใน google.rpc.ErrorInfo ของ ezcut-db
const Domain = "ezcut-db"

// Error error ของบริการล็อกอิน แปลงเป็น gRPC status พร้อม ErrorInfo ได้เอง
type Error struct {
	Code    codes.Code
	Reason  dbv1.AuthErrorReason
	Message string
}

func (e *Error) Error() string { return e.Message }

// ReasonName ชื่อเหตุผลที่ส่งใน ErrorInfo (ตัด AUTH_ERROR_REASON_ ออก)
func (e *Error) ReasonName() string {
	return strings.TrimPrefix(e.Reason.String(), "AUTH_ERROR_REASON_")
}

// GRPCStatus ให้ grpc-go แปลง error นี้เป็น status ตอนคืนจาก handler
func (e *Error) GRPCStatus() *status.Status {
	st := status.New(e.Code, e.Message)
	if e.Reason == dbv1.AuthErrorReason_AUTH_ERROR_REASON_UNSPECIFIED {
		return st
	}
	if d, err := st.WithDetails(&errdetails.ErrorInfo{Reason: e.ReasonName(), Domain: Domain}); err == nil {
		return d
	}
	return st
}

func newErr(code codes.Code, reason dbv1.AuthErrorReason, msg string) *Error {
	return &Error{Code: code, Reason: reason, Message: msg}
}

// ข้อความตามระบบเดิม (LoginController / LotteryTempClosePolicy / saveChangePassword)
var (
	errOwnerNotFound  = newErr(codes.NotFound, dbv1.AuthErrorReason_AUTH_ERROR_REASON_OWNER_NOT_FOUND, "ไม่พบเว็บนี้")
	errInvalid        = newErr(codes.Unauthenticated, dbv1.AuthErrorReason_AUTH_ERROR_REASON_INVALID_CREDENTIALS, "รหัสผู้ใช้หรือรหัสผ่านไม่ถูกต้อง")
	errLockedOut      = newErr(codes.PermissionDenied, dbv1.AuthErrorReason_AUTH_ERROR_REASON_LOCKED_OUT, "รหัสผู้ใช้นี้มีการใส่รหัสผิดมากเกินไป กรุณาติดต่อแอดมิน")
	errSuspended      = newErr(codes.PermissionDenied, dbv1.AuthErrorReason_AUTH_ERROR_REASON_SUSPENDED, "รหัสผู้ใช้ถูกระงับโปรดติดต่อแอดมิน")
	errMasterSuspend  = newErr(codes.PermissionDenied, dbv1.AuthErrorReason_AUTH_ERROR_REASON_SUSPENDED, "รหัสผู้ใช้ถูกระงับ")
	errMembersOff     = newErr(codes.PermissionDenied, dbv1.AuthErrorReason_AUTH_ERROR_REASON_MEMBERS_DISABLED, "การใช้งานผู้ใช้ถูกปิดอยู่ กรุณาลองภายหลัง")
	errNoPermission   = newErr(codes.PermissionDenied, dbv1.AuthErrorReason_AUTH_ERROR_REASON_NO_PERMISSION, "ผู้ใช้ยังไม่ได้ถูกกำหนดสิทธิ์ กรุณาติดต่อแอดมิน")
	errTempClosed     = newErr(codes.PermissionDenied, dbv1.AuthErrorReason_AUTH_ERROR_REASON_TEMP_CLOSED, "ระบบปิดรับชั่วคราว กรุณาลองใหม่ภายหลัง")
	errSessionInvalid = newErr(codes.Unauthenticated, dbv1.AuthErrorReason_AUTH_ERROR_REASON_SESSION_INVALID, "กรุณาเข้าสู่ระบบ")
	errSessionEnded   = newErr(codes.Unauthenticated, dbv1.AuthErrorReason_AUTH_ERROR_REASON_SESSION_ENDED, "มีการเข้าสู่ระบบจากที่อื่นหรือออกจากระบบแล้ว กรุณาเข้าสู่ระบบใหม่")
	errSessionExpired = newErr(codes.Unauthenticated, dbv1.AuthErrorReason_AUTH_ERROR_REASON_SESSION_EXPIRED, "ไม่ได้ใช้งานนานเกินไป กรุณาเข้าสู่ระบบใหม่")
	errSessionUserOff = newErr(codes.Unauthenticated, dbv1.AuthErrorReason_AUTH_ERROR_REASON_SUSPENDED, "รหัสผู้ใช้ถูกระงับโปรดติดต่อแอดมิน")
	errWrongPassword  = newErr(codes.FailedPrecondition, dbv1.AuthErrorReason_AUTH_ERROR_REASON_WRONG_PASSWORD, "รหัสผ่านเก่าไม่ถูกต้อง")
	errMissing        = newErr(codes.InvalidArgument, dbv1.AuthErrorReason_AUTH_ERROR_REASON_UNSPECIFIED, "กรุณากรอกรหัสผู้ใช้และรหัสผ่าน")
	errTooLong        = newErr(codes.InvalidArgument, dbv1.AuthErrorReason_AUTH_ERROR_REASON_UNSPECIFIED, "รหัสผู้ใช้หรือรหัสผ่านยาวเกินไป")
	errInternal       = newErr(codes.Internal, dbv1.AuthErrorReason_AUTH_ERROR_REASON_UNSPECIFIED, "ระบบมีปัญหา!! โปรดกลับมาใช้อีกครั้งภายหลัง")
)
