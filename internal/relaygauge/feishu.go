package relaygauge

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"
)

func newFeishuClient() *http.Client {
	return &http.Client{
		Transport:     safeRelayTransport,
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (h *benchmarkHandler) sendFeishu(ctx context.Context, robot feishuRobot, text, label string) error {
	result := label + h.postFeishu(ctx, robot, text)
	return h.workspace.transaction(func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE feishu_robot SET last_ms=CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000 AS SIGNED),last_result=? WHERE id=1 AND credentials=?`, result, robot.sealed)
		return err
	})
}

func (h *benchmarkHandler) postFeishu(ctx context.Context, robot feishuRobot, text string) string {
	if !feishuWebhook.MatchString(robot.Webhook) {
		return "失败：机器人地址无效。"
	}
	message := map[string]any{"msg_type": "text", "content": map[string]string{"text": text}}
	if robot.Secret != "" {
		stamp := strconv.FormatInt(time.Now().Unix(), 10)
		mac := hmac.New(sha256.New, []byte(stamp+"\n"+robot.Secret))
		message["timestamp"] = stamp
		message["sign"] = base64.StdEncoding.EncodeToString(mac.Sum(nil))
	}
	payload, err := json.Marshal(message)
	if err != nil {
		return "失败：消息编码异常。"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, robot.Webhook, bytes.NewReader(payload))
	if err != nil {
		return "失败：机器人地址无效。"
	}
	req.Header.Set("Content-Type", "application/json")
	response, err := h.feishu.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return "失败：连接飞书超时。"
		}
		return "失败：无法连接飞书。"
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "失败：飞书返回 HTTP " + strconv.Itoa(response.StatusCode) + "。"
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 8193))
	if errors.Is(err, context.DeadlineExceeded) {
		return "失败：读取飞书响应超时。"
	}
	var reply struct {
		Code       *int `json:"code"`
		StatusCode *int `json:"StatusCode"`
	}
	if err != nil || len(body) > 8192 || json.Unmarshal(body, &reply) != nil || reply.Code == nil && reply.StatusCode == nil {
		return "失败：飞书响应异常。"
	}
	for _, code := range []*int{reply.Code, reply.StatusCode} {
		if code == nil || *code == 0 {
			continue
		}
		if *code == 19021 {
			return "失败：请检查签名密钥与服务器时间。"
		}
		return "失败：飞书拒绝消息，请检查机器人及安全设置。"
	}
	return "发送成功。"
}
