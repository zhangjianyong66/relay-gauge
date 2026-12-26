package relaygauge

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"strings"

	"relaygauge/internal/openai"
)

func (s *store) saveStationGenerationURL(stationID int64, rawURL string) (string, error) {
	baseURL := strings.TrimSpace(rawURL)
	if baseURL != "" {
		target, err := url.Parse(baseURL)
		if err != nil || !relayPublicURL(target) {
			return "", validationError("生成 API 地址必须是公开可访问的 HTTPS 地址。")
		}
		if _, err := openai.ChatEndpoint(baseURL); err != nil {
			return "", validationError("生成 API 地址格式无效，请使用不含认证信息、查询参数或片段的 HTTPS 地址。")
		}
	}
	err := s.workbenchWrite(context.Background(), configChanged, func(ctx context.Context, tx *sql.Tx) error {
		var connectionID int64
		err := tx.QueryRowContext(ctx, "SELECT id FROM relay_connections WHERE station_id = ? FOR UPDATE", stationID).Scan(&connectionID)
		if errors.Is(err, sql.ErrNoRows) {
			return validationError("请选择已导入的中转站。")
		}
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO station_generation_settings (station_id, base_url)
			VALUES (?, NULLIF(?, '')) ON DUPLICATE KEY UPDATE base_url = NULLIF(?, '')`, stationID, baseURL, baseURL)
		return err
	})
	return baseURL, err
}
