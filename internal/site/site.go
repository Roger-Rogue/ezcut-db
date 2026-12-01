// Package site ข้อมูลของเว็บ (ezcut.db.v1.SiteService)
package site

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	dbv1 "github.com/Roger-Rogue/ezcut-db/gen/ezcut/db/v1"
)

// Service บริการข้อมูลเว็บ
type Service struct {
	dbv1.UnimplementedSiteServiceServer
	db  *sql.DB
	log *slog.Logger
}

// New สร้างบริการ
func New(db *sql.DB, log *slog.Logger) *Service {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{db: db, log: log}
}

// GetSite หาเว็บจากโดเมน
func (s *Service) GetSite(ctx context.Context, req *dbv1.GetSiteRequest) (*dbv1.GetSiteResponse, error) {
	domain := strings.ToLower(strings.TrimSpace(req.GetDomain()))
	var (
		res     dbv1.GetSiteResponse
		brand   sql.NullString
		logo    sql.NullString
		theme   sql.NullString
		marquee sql.NullString
	)
	// โดเมนที่ผูกไว้ก่อน ไม่พบใช้เว็บแรกที่เปิดใช้งาน
	err := s.db.QueryRowContext(ctx, `
		SELECT s.id, s.code, s.name, st.brand_name, st.logo_url, st.theme, st.marquee_text
		FROM sites s
		LEFT JOIN site_settings st ON st.site_id = s.id
		LEFT JOIN site_domains d ON d.site_id = s.id AND d.domain = ? AND d.is_active = 1
		WHERE s.is_active = 1
		ORDER BY d.domain IS NULL, s.id
		LIMIT 1`, domain).
		Scan(&res.Id, &res.Code, &res.Name, &brand, &logo, &theme, &marquee)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "ไม่พบเว็บนี้")
	}
	if err != nil {
		s.log.Error("site", "op", "get", "error", err.Error())
		return nil, status.Error(codes.Internal, "ระบบมีปัญหา!! โปรดกลับมาใช้อีกครั้งภายหลัง")
	}
	if brand.Valid && strings.TrimSpace(brand.String) != "" {
		res.Name = brand.String
	}
	res.LogoUrl = logo.String
	res.ThemeJson = theme.String
	for _, line := range strings.Split(marquee.String, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			res.Marquee = append(res.Marquee, line)
		}
	}
	return &res, nil
}
