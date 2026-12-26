package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
)

const feishuSchema = `CREATE TABLE IF NOT EXISTS feishu_robot (
	id TINYINT PRIMARY KEY,
	credentials BLOB NOT NULL,
	cursor_id BIGINT NOT NULL,
	revision BIGINT NOT NULL DEFAULT 1,
	last_ms BIGINT NOT NULL DEFAULT 0,
	last_result VARCHAR(160) NOT NULL DEFAULT ''
) ENGINE=InnoDB`

var feishuWebhook = regexp.MustCompile(`^https://open\.feishu\.cn/open-apis/bot/v2/hook/[a-zA-Z0-9_-]{1,128}$`)

type feishuRobot struct {
	Webhook string
	Secret  string
	Origin  string
	sealed  []byte
}

type feishuStatus struct {
	Configured bool   `json:"configured"`
	Signed     bool   `json:"signed"`
	Origin     string `json:"origin"`
	LastMS     int64  `json:"last_ms"`
	LastResult string `json:"last_result"`
}

func (s *store) feishuConfig(origin string, data map[string]json.RawMessage) (feishuRobot, feishuStatus, error) {
	var robot feishuRobot
	var status feishuStatus
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `SELECT credentials,last_ms,last_result FROM feishu_robot WHERE id=1 FOR UPDATE`).Scan(&robot.sealed, &status.LastMS, &status.LastResult)
		if err == nil {
			payload, err := s.openRelayValue("feishu", nil, robot.sealed)
			if err != nil {
				return err
			}
			if err := json.Unmarshal(payload, &robot); err != nil {
				return err
			}
		} else if err != sql.ErrNoRows {
			return err
		}
		if data == nil {
			return nil
		}
		status = feishuStatus{}
		for key, raw := range data {
			var value *string
			if json.Unmarshal(raw, &value) != nil || value == nil || (key != "webhook" && key != "secret") {
				return validationError("飞书机器人设置无效。")
			}
			if key == "webhook" {
				robot.Webhook = strings.TrimSpace(*value)
			} else {
				robot.Secret = strings.TrimSpace(*value)
			}
		}
		if _, ok := data["webhook"]; ok && robot.Webhook == "" {
			robot = feishuRobot{}
			_, err := tx.ExecContext(ctx, `DELETE FROM feishu_robot WHERE id=1`)
			return err
		}
		if !feishuWebhook.MatchString(robot.Webhook) {
			return validationError("请填写飞书群自定义机器人的 HTTPS Webhook 地址。")
		}
		if len(robot.Secret) > 256 || strings.ContainsAny(robot.Secret, "\r\n\x00") {
			return validationError("飞书签名密钥格式无效。")
		}
		robot.Origin = origin
		payload, err := json.Marshal(robot)
		if err != nil {
			return err
		}
		robot.sealed, err = s.sealRelayValue("feishu", nil, payload)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO feishu_robot(id,credentials,cursor_id)
			VALUES(1,?,(SELECT COALESCE(MAX(id),0) FROM workspace_notifications))
			ON DUPLICATE KEY UPDATE credentials=?,revision=revision+1,last_ms=0,last_result=''`, robot.sealed, robot.sealed)
		return err
	})
	if data != nil && err == nil {
		signalBackground(s.feishuWake)
	}
	status.Configured = robot.Webhook != ""
	status.Signed = robot.Secret != ""
	status.Origin = robot.Origin
	return robot, status, err
}

func (h *benchmarkHandler) feishuSettings(w http.ResponseWriter, r *http.Request, data map[string]json.RawMessage) {
	if h.workspace == nil {
		writeStoreResult(w, http.StatusOK, nil, errStoreUnavailable)
		return
	}
	if r.URL.Path == "/api/notifications/feishu/test" {
		robot, _, err := h.workspace.feishuConfig("", nil)
		if err == nil && (len(data) != 0 || robot.Webhook == "") {
			err = validationError("请先保存飞书机器人，再测试发送。")
		}
		if err == nil {
			err = h.sendFeishu(r.Context(), robot, "RelayGauge 飞书通知测试", "测试")
		}
		if err != nil {
			writeStoreResult(w, http.StatusOK, nil, err)
			return
		}
		data = nil
	}
	origin, secure, valid := canonicalOrigin(r.Header.Get("Origin"))
	if data != nil {
		parsed, err := url.Parse(origin)
		if !valid || err != nil || (!secure && !loopbackHost(parsed.Hostname())) {
			writeError(w, http.StatusBadRequest, "请从 HTTPS 工作台或本机回环地址保存机器人设置。")
			return
		}
	}
	_, status, err := h.workspace.feishuConfig(origin, data)
	writeStoreResult(w, http.StatusOK, status, err)
}

func loopbackHost(host string) bool {
	addr, err := netip.ParseAddr(host)
	return host == "localhost" || err == nil && addr.IsLoopback()
}
