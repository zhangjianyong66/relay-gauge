package relaygauge

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"golang.org/x/net/html"

	"relaygauge/internal/openai"
)

const fixedPrompt = "每次独立完成同一道题：创建一个可直接在浏览器中打开的 HTML，用内联 SVG 绘制一只鹈鹕骑自行车的 2D 动画。" +
	"打开即播放。构图、造型与运动实现由本次生成决定。\n\n" +
	"仅使用当前提示中的信息，从零编写完整 HTML。不要读取任何文件、查找示例、联网、调用其他技能或委派任务。" +
	"将所需样式与动画逻辑包含在文件内，不引用外部资源。"

var htmlDoctype = regexp.MustCompile(`(?i)^<!doctype[\t\n\f\r ]+html(?:[\t\n\f\r ]|>)`)

func fetchModels(ctx context.Context, baseURL, apiKey string) ([]string, error) {
	return openai.FetchModels(ctx, baseURL, apiKey, http.DefaultTransport)
}

func fetchRelayModels(ctx context.Context, baseURL, apiKey string) ([]string, error) {
	return openai.FetchModels(ctx, baseURL, apiKey, safeRelayTransport)
}

func fetchModelsWithTransport(ctx context.Context, baseURL, apiKey string, transport http.RoundTripper) ([]string, error) {
	return openai.FetchModels(ctx, baseURL, apiKey, transport)
}

func generate(ctx context.Context, task runTask, progress func(openai.Metrics)) (string, openai.Metrics, error) {
	if err := validateGPTModel(task.model); err != nil {
		return "", openai.Metrics{}, err
	}
	transport, err := stationNodeTransportSnapshot(task.route.node, task.relay)
	if err != nil {
		return "", openai.Metrics{}, err
	}
	var routeObservation *routeTrip
	if task.route.auto {
		routeObservation = &routeTrip{rt: transport}
		transport = routeObservation
	}
	var completion openai.Completion
	capture := &detectionRequestIDTransport{next: transport, expectedHeader: task.requestIDHeader, groupKey: task.apiKey}
	if task.totalTimeout > 0 && task.idleTimeout > 0 {
		completion, err = openai.StreamWithLimits(ctx, task.baseURL, task.model, task.apiKey, fixedPrompt, capture, progress, task.totalTimeout, task.idleTimeout)
	} else {
		completion, err = openai.Stream(ctx, task.baseURL, task.model, task.apiKey, fixedPrompt, capture, progress)
	}
	metrics := completion.Metrics
	metrics.UpstreamRequestID = capture.id
	if routeObservation != nil && ctx.Err() == nil {
		first := time.Duration(0)
		if metrics.FirstTextMS != nil {
			first = time.Duration(*metrics.FirstTextMS) * time.Millisecond
		}
		task.owner.observeTrip(trafficKey{station: task.stationID, version: task.route.version, model: task.model, protocol: "responses", stream: true}, task.route, routeObservation, err == nil, first)
	}
	if err != nil {
		return "", metrics, err
	}
	document := completeHTML(completion.Text)
	if document == "" {
		metrics.FailureKind = "invalid_html"
		return "", metrics, errors.New("模型正文里没有包含完整内联 SVG 的 HTML 文档。")
	}
	return document, metrics, nil
}

func completeHTML(source string) string {
	tokenizer := html.NewTokenizer(strings.NewReader(source))
	doctype, start := -1, -1
	offset, templateDepth, svgDepth := 0, 0, 0
	hasSVG := false
	for {
		tokenizer.AllowCDATA(svgDepth > 0)
		kind := tokenizer.Next()
		raw := tokenizer.Raw()
		tokenStart := offset
		offset += len(raw)
		switch kind {
		case html.ErrorToken:
			return ""
		case html.DoctypeToken:
			if start == -1 && templateDepth == 0 && htmlDoctype.Match(raw) {
				doctype = tokenStart
			}
		case html.TextToken:
			if start == -1 && len(bytes.TrimSpace(raw)) > 0 {
				doctype = -1
			}
		case html.StartTagToken, html.SelfClosingTagToken:
			name, _ := tokenizer.TagName()
			tag := string(name)
			if tag == "template" && kind == html.StartTagToken {
				templateDepth++
			}
			if templateDepth > 0 || kind == html.SelfClosingTagToken {
				if kind == html.SelfClosingTagToken && svgDepth > 0 {
					tokenizer.NextIsNotRawText()
				}
				if start == -1 {
					doctype = -1
				}
				continue
			}
			if start == -1 {
				if tag != "html" {
					doctype = -1
					continue
				}
				start = tokenStart
				if doctype != -1 {
					start = doctype
				}
			} else if tag == "svg" {
				svgDepth++
			}
		case html.EndTagToken:
			name, _ := tokenizer.TagName()
			tag := string(name)
			if templateDepth > 0 {
				if tag == "template" {
					templateDepth--
				}
				continue
			}
			if start == -1 {
				continue
			}
			switch tag {
			case "svg":
				if svgDepth > 0 {
					svgDepth--
					hasSVG = svgDepth == 0
				}
			case "html":
				if hasSVG && svgDepth == 0 {
					return source[start:offset]
				}
				doctype, start, svgDepth, hasSVG = -1, -1, 0, false
			}
		}
	}
}
