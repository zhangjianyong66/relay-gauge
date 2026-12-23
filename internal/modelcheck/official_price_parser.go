package modelcheck

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"regexp"
	"strings"
	"time"
)

const priceSource = "https://developers.openai.com/api/docs/pricing.md"

type priceRate struct {
	Input      string `json:"input"`
	Output     string `json:"output"`
	Cached     string `json:"cached"`
	LongInput  string `json:"long_input"`
	LongOutput string `json:"long_output"`
	LongCached string `json:"long_cached"`
	Threshold  int64  `json:"threshold"`
}

func priceModel(model string) string {
	return strings.TrimPrefix(strings.ToLower(strings.TrimSpace(model)), "openai/")
}

func (p priceRate) snapshot() codexRequestCostSnapshot {
	s := codexRequestCostSnapshot{CachedPrice: p.Cached, LongCachedPrice: p.LongCached, Currency: "USD", InputPricePerMillion: p.Input, OutputPricePerMillion: p.Output}
	if p.LongInput != "" && p.LongOutput != "" {
		s.LongContext = true
		s.LongContextThreshold = p.Threshold
		s.LongContextInputMultiplier = priceRatio(p.LongInput, p.Input)
		s.LongContextOutputMultiplier = priceRatio(p.LongOutput, p.Output)
	}
	return s
}

func priceRatio(value, base string) string {
	numerator, ok := new(big.Rat).SetString(value)
	denominator, baseOK := new(big.Rat).SetString(base)
	if !ok || !baseOK || denominator.Sign() == 0 {
		return ""
	}
	result := strings.TrimRight(strings.TrimRight(new(big.Rat).Quo(numerator, denominator).FloatString(8), "0"), ".")
	if result == "" {
		return "0"
	}
	return result
}

var priceDecimal = regexp.MustCompile(`^\$([0-9]+(?:\.[0-9]{1,12})?)$`)
var priceModelPattern = regexp.MustCompile(`^(?:gpt-[0-9][a-z0-9.-]*|gpt-search-api|chat-latest)$`)
var priceThreshold = regexp.MustCompile(`(?i)up to ([0-9,]+) input tokens`)

func parsePriceCell(cell string, required bool) (string, error) {
	cell = strings.TrimSpace(cell)
	if cell == "-" && !required {
		return "", nil
	}
	match := priceDecimal.FindStringSubmatch(cell)
	if match == nil {
		return "", fmt.Errorf("无法识别官方价格 %q", cell)
	}
	value, _ := new(big.Rat).SetString(match[1])
	if len(strings.Split(match[1], ".")[0]) > 18 || value.Sign() < 0 {
		return "", errors.New("官方价格超出存储范围")
	}
	return formatRequestCost(value), nil
}

func fetchPrices(ctx context.Context, transport http.RoundTripper) (map[string]priceRate, error) {
	if transport == nil {
		return nil, errors.New("核查代理不可用，请检查代理配置。")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, priceSource, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", "text/markdown")
	client := &http.Client{Transport: transport, Timeout: 20 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return errors.New("官方价格地址发生重定向") }}
	response, err := client.Do(request)
	if err != nil {
		return nil, errors.New("通过代理获取官方价格失败，请检查代理连接和目标站点。")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("官方价格返回 HTTP %d", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, 2<<20+1))
	if err != nil {
		return nil, err
	}
	if len(data) > 2<<20 {
		return nil, errors.New("官方价格文档过大")
	}
	return parseOfficialPrices(string(data))
}

// Parse only explicit Standard text-token tables. Headers bind prices to columns.
func parseOfficialPrices(document string) (map[string]priceRate, error) {
	if !strings.Contains(document, "Prices per 1M tokens.") {
		return nil, errors.New("无法确认官方价格单位")
	}
	prices := make(map[string]priceRate)
	longRows := make(map[string]priceRate)
	standard, specialized, flagship := false, false, false
	var headers map[string]int
	threshold := int64(0)
	if match := priceThreshold.FindStringSubmatch(document); match != nil {
		value, _ := new(big.Int).SetString(strings.ReplaceAll(match[1], ",", ""), 10)
		if value != nil && value.IsInt64() {
			threshold = value.Int64()
		}
	}
	for _, line := range strings.Split(document, "\n") {
		line = strings.TrimSpace(line)
		if specialized && strings.HasPrefix(line, `<a id="`) {
			specialized = false
		}
		if strings.Contains(line, `id="specialized-models"`) {
			specialized = true
			standard = false
		}
		switch line {
		case "Standard":
			standard = true
		case "Fast", "Ultrafast", "Batch", "Flex":
			standard = false
		}
		if strings.HasPrefix(line, "### ") {
			flagship = line == "### Standard pricing data"
			headers = nil
		}
		if !standard || (!flagship && !specialized) || !strings.HasPrefix(line, "|") {
			continue
		}
		cells := strings.Split(strings.Trim(line, "|"), "|")
		for i := range cells {
			cells[i] = strings.TrimSpace(cells[i])
		}
		if slicesHeader(cells, "Model") {
			if specialized && !slicesHeader(cells, "Category") {
				headers = nil
				continue
			}
			headers = make(map[string]int, len(cells))
			for i, cell := range cells {
				headers[cell] = i
			}
			continue
		}
		if headers == nil {
			continue
		}
		if len(cells) != len(headers) {
			return nil, errors.New("官方价格表列数发生变化")
		}
		if strings.HasPrefix(cells[0], "---") {
			continue
		}
		modelIndex, ok := headers["Model"]
		if !ok {
			continue
		}
		model := cells[modelIndex]
		isLong := strings.HasSuffix(model, " (long context)")
		model = strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(model, " (long context)"), " (short context)"), " (<272K context length)")
		if len(model) > 191 || !priceModelPattern.MatchString(model) {
			continue
		}
		inputKey, outputKey, cachedKey := "Input", "Output", "Cached input"
		if _, ok := headers["Short context input"]; ok {
			inputKey, outputKey, cachedKey = "Short context input", "Short context output", "Short context cached input"
		}
		read := func(key string, required bool) (string, error) {
			index, exists := headers[key]
			if !exists {
				if required {
					return "", fmt.Errorf("官方价格缺少 %s 列", key)
				}
				return "", nil
			}
			return parsePriceCell(cells[index], required)
		}
		// A dash-only specialized long row explicitly has no long-context rate.
		if isLong && cells[headers[inputKey]] == "-" && cells[headers[outputKey]] == "-" {
			continue
		}
		p := priceRate{}
		var err error
		if p.Input, err = read(inputKey, true); err != nil {
			return nil, fmt.Errorf("%s: %w", model, err)
		}
		if p.Output, err = read(outputKey, true); err != nil {
			return nil, fmt.Errorf("%s: %w", model, err)
		}
		if p.Cached, err = read(cachedKey, false); err != nil {
			return nil, err
		}
		if isLong {
			if old, exists := longRows[model]; exists && old != p {
				return nil, errors.New("官方长上下文报价冲突")
			}
			longRows[model] = p
			continue
		}
		if _, exists := headers["Long context input"]; exists {
			if p.LongInput, err = read("Long context input", false); err != nil {
				return nil, err
			}
			if p.LongOutput, err = read("Long context output", false); err != nil {
				return nil, err
			}
			if p.LongCached, err = read("Long context cached input", false); err != nil {
				return nil, err
			}
			if p.LongInput != "" {
				p.Threshold = threshold
			}
		}
		if old, exists := prices[model]; exists && old != p {
			return nil, fmt.Errorf("%s 官方报价冲突", model)
		}
		prices[model] = p
	}
	for model, long := range longRows {
		p, exists := prices[model]
		if !exists {
			return nil, fmt.Errorf("%s 缺少普通上下文价格", model)
		}
		p.LongInput, p.LongOutput, p.LongCached, p.Threshold = long.Input, long.Output, long.Cached, threshold
		prices[model] = p
	}
	if len(prices) == 0 {
		return nil, errors.New("官方文档中未找到 Standard 文本价格")
	}
	for model, p := range prices {
		if (p.LongInput == "") != (p.LongOutput == "") {
			return nil, fmt.Errorf("%s 长上下文价格不完整", model)
		}
		if p.LongInput != "" {
			if p.Threshold <= 0 {
				return nil, errors.New("无法识别长上下文阈值")
			}
			for _, pair := range [][2]string{{p.LongInput, p.Input}, {p.LongOutput, p.Output}} {
				multiplier := priceRatio(pair[0], pair[1])
				m, ok := new(big.Rat).SetString(multiplier)
				base, _ := new(big.Rat).SetString(pair[1])
				long, _ := new(big.Rat).SetString(pair[0])
				if !ok || new(big.Rat).Mul(m, base).Cmp(long) != 0 || len(strings.Split(multiplier, ".")[0]) > 10 {
					return nil, fmt.Errorf("%s 长上下文倍率无法精确保存", model)
				}
			}
		}
	}
	return prices, nil
}

func slicesHeader(cells []string, name string) bool {
	for _, cell := range cells {
		if cell == name {
			return true
		}
	}
	return false
}
