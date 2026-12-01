// Package server เปิด gRPC ให้ ezcut-core เรียก (ezcut-db ไม่เปิดให้ browser เรียกตรง)
//
// ตอนนี้มีแค่ health check บริการแต่ละงาน (ล็อกอิน งวด แทงโพย ...) เพิ่มทีละชุด
package server

import (
	"context"
	"crypto/subtle"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// New สร้าง gRPC server พร้อม health check ถ้ามี token ทุกคำขอ (ยกเว้น health) ต้องส่ง "authorization: Bearer <token>"
func New(token string, register ...func(*grpc.Server)) *grpc.Server {
	var opts []grpc.ServerOption
	if token != "" {
		opts = append(opts, grpc.UnaryInterceptor(tokenInterceptor(token)))
	}
	g := grpc.NewServer(opts...)
	healthpb.RegisterHealthServer(g, health.NewServer())
	for _, r := range register {
		r(g)
	}
	return g
}

func tokenInterceptor(token string) grpc.UnaryServerInterceptor {
	want := []byte("Bearer " + token)
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if strings.HasPrefix(info.FullMethod, "/grpc.health.v1.Health/") {
			return handler(ctx, req)
		}
		md, _ := metadata.FromIncomingContext(ctx)
		got := md.Get("authorization")
		if len(got) != 1 || subtle.ConstantTimeCompare([]byte(got[0]), want) != 1 {
			return nil, status.Error(codes.Unauthenticated, "token ไม่ถูกต้อง")
		}
		return handler(ctx, req)
	}
}
