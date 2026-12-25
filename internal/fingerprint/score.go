package fingerprint

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	lmfpd "github.com/Ikaleio/dubias/sdk/go"
	"relaygauge/internal/dubiaspackage"
)

const (
	ProtocolVersion  = 1
	MaxInputBytes    = 1 << 20
	MaxOutputBytes   = 256 << 10
	MaxTextBytes     = 128 << 10
	ScoreTimeout     = 5 * time.Second
	ExpectedAnswers  = 3
	MaxExpectedCount = 10000
)

const (
	statusScored       = "scored"
	statusInsufficient = "insufficient"
	statusNotModel     = "not_model"
	statusFailed       = "failed"
)

var (
	errInvalidProtocol = errors.New("invalid fingerprint protocol")
	errInvalidPackage  = errors.New("invalid fingerprint package")
	errScoringFailed   = errors.New("fingerprint scoring failed")
)

type Input struct {
	ProtocolVersion int      `json:"protocol_version"`
	PackageID       string   `json:"package_id"`
	Outputs         []Output `json:"outputs"`
}

type Output struct {
	Text          string `json:"text"`
	ExpectedCount int    `json:"expected_count"`
}

type Candidate struct {
	Model       string   `json:"model"`
	DisplayName string   `json:"display_name"`
	Family      string   `json:"family"`
	FamilyName  string   `json:"family_name"`
	Score       float64  `json:"score"`
	Probability *float64 `json:"probability"`
}

type Diagnostic struct {
	Index              int  `json:"index"`
	ParsedNumbers      int  `json:"parsed_numbers"`
	MinimumNumbers     int  `json:"minimum_numbers"`
	Accepted           bool `json:"accepted"`
	RawOutOfRangeCount int  `json:"raw_out_of_range_count"`
}

type Response struct {
	ProtocolVersion   int          `json:"protocol_version"`
	PackageID         string       `json:"package_id"`
	Status            string       `json:"status"`
	ValidAnswerCount  int          `json:"valid_answer_count"`
	Candidates        []Candidate  `json:"candidates"`
	Diagnostics       []Diagnostic `json:"diagnostics"`
	Probability       *float64     `json:"probability,omitempty"`
	ProbabilityStatus string       `json:"probability_status,omitempty"`
	ErrorCode         string       `json:"error_code,omitempty"`
}

type Config struct {
	PackageDir    string
	PackageDigest string
	Timeout       time.Duration
}

func DecodeInput(reader io.Reader) (Input, error) {
	data, err := io.ReadAll(io.LimitReader(reader, MaxInputBytes+1))
	if err != nil || len(data) > MaxInputBytes {
		return Input{}, errInvalidProtocol
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var input Input
	if err := decoder.Decode(&input); err != nil {
		return Input{}, errInvalidProtocol
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return Input{}, errInvalidProtocol
	}
	if err := validateInput(input); err != nil {
		return Input{}, err
	}
	return input, nil
}

func Handle(ctx context.Context, reader io.Reader, writer io.Writer, config Config) error {
	input, err := DecodeInput(reader)
	if err != nil {
		return writeFailure(writer, "", errorCode(err))
	}
	response, err := Score(ctx, input, config)
	if err != nil {
		return writeFailure(writer, input.PackageID, errorCode(err))
	}
	return EncodeResponse(writer, response)
}

func EncodeResponse(writer io.Writer, response Response) error {
	response.ProtocolVersion = ProtocolVersion
	data, err := json.Marshal(response)
	if err != nil || len(data) > MaxOutputBytes {
		return errScoringFailed
	}
	data = append(data, '\n')
	if len(data) > MaxOutputBytes {
		return errScoringFailed
	}
	_, err = writer.Write(data)
	return err
}

func Score(parent context.Context, input Input, config Config) (Response, error) {
	if err := validateInput(input); err != nil {
		return Response{}, err
	}
	if !isDigest(input.PackageID) || !isDigest(config.PackageDigest) || input.PackageID != config.PackageDigest || config.PackageDir == "" {
		return Response{}, errInvalidPackage
	}
	timeout := config.Timeout
	if timeout <= 0 || timeout > ScoreTimeout {
		timeout = ScoreTimeout
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	type result struct {
		analysis *lmfpd.Analysis
		err      error
	}
	done := make(chan result, 1)
	go func() {
		if err := dubiaspackage.Verify(config.PackageDir, config.PackageDigest, true); err != nil {
			done <- result{err: errInvalidPackage}
			return
		}
		candidateIDs, allowUncalibrated, err := readPackageContract(config.PackageDir)
		if err != nil {
			done <- result{err: errInvalidPackage}
			return
		}
		detector, err := lmfpd.Load(ctx, lmfpd.LoadOptions{Sources: []string{config.PackageDir}})
		if err != nil {
			done <- result{err: errScoringFailed}
			return
		}
		analysis, err := detector.Analyze(toSDKOutputs(input.Outputs), true)
		if err != nil || analysis == nil {
			done <- result{err: errScoringFailed}
			return
		}
		if err := validateAnalysis(analysis, candidateIDs, allowUncalibrated); err != nil {
			done <- result{err: errScoringFailed}
			return
		}
		done <- result{analysis: analysis}
	}()

	select {
	case <-ctx.Done():
		return Response{}, errScoringFailed
	case result := <-done:
		if result.err != nil {
			return Response{}, result.err
		}
		return responseFromAnalysis(input.PackageID, result.analysis), nil
	}
}

func responseFromAnalysis(packageID string, analysis *lmfpd.Analysis) Response {
	response := Response{
		PackageID:         packageID,
		ValidAnswerCount:  analysis.UsedOutputs,
		Candidates:        make([]Candidate, 0, len(analysis.Results)),
		Diagnostics:       make([]Diagnostic, len(analysis.Diagnostics)),
		Probability:       analysis.Probability,
		ProbabilityStatus: analysis.ProbabilityStatus,
	}
	for index, diagnostic := range analysis.Diagnostics {
		response.Diagnostics[index] = Diagnostic{
			Index: diagnostic.Index, ParsedNumbers: diagnostic.ParsedNumbers,
			MinimumNumbers: diagnostic.MinimumNumbers, Accepted: diagnostic.Accepted,
			RawOutOfRangeCount: diagnostic.RawOutOfRangeCount,
		}
	}
	for _, result := range analysis.Results {
		response.Candidates = append(response.Candidates, Candidate{
			Model: result.Model, DisplayName: result.DisplayName, Family: result.Family,
			FamilyName: result.FamilyName, Score: result.Score, Probability: result.Probability,
		})
	}
	switch analysis.Decision {
	case "scored":
		response.Status = statusScored
	case "unscorable":
		response.Status = statusInsufficient
	case "not_model":
		response.Status = statusNotModel
	default:
		response.Status = statusFailed
		response.ErrorCode = "unexpected_decision"
	}
	return response
}

func validateInput(input Input) error {
	if input.ProtocolVersion != ProtocolVersion || !isDigest(input.PackageID) || len(input.Outputs) != ExpectedAnswers {
		return errInvalidProtocol
	}
	for _, output := range input.Outputs {
		if len(output.Text) == 0 || len([]byte(output.Text)) > MaxTextBytes || output.ExpectedCount < 1 || output.ExpectedCount > MaxExpectedCount {
			return errInvalidProtocol
		}
	}
	return nil
}

func validateAnalysis(analysis *lmfpd.Analysis, candidateIDs []string, allowUncalibrated bool) error {
	if analysis == nil || analysis.UsedOutputs < 0 || analysis.UsedOutputs > ExpectedAnswers || len(analysis.Diagnostics) != ExpectedAnswers {
		return errScoringFailed
	}
	for index, diagnostic := range analysis.Diagnostics {
		if diagnostic.Index != index || diagnostic.ParsedNumbers < 0 || diagnostic.MinimumNumbers < 0 {
			return errScoringFailed
		}
	}
	if analysis.Decision != "scored" && analysis.Decision != "unscorable" && analysis.Decision != "not_model" {
		return errScoringFailed
	}
	if analysis.Decision != "scored" {
		if len(analysis.Results) != 0 || analysis.RankingScore != nil || analysis.Probability != nil {
			return errScoringFailed
		}
		return nil
	}
	if analysis.UsedOutputs != ExpectedAnswers || len(analysis.Results) != len(candidateIDs) {
		return errScoringFailed
	}
	candidates := make([]Candidate, len(analysis.Results))
	for index, result := range analysis.Results {
		candidates[index] = Candidate{
			Model: result.Model, Score: result.Score, Probability: result.Probability,
		}
	}
	return validateCandidateRanking(candidates, analysis.Probability, analysis.ProbabilityStatus, candidateIDs, allowUncalibrated)
}

func validateCandidateRanking(candidates []Candidate, topProbability *float64, probabilityStatus string, candidateIDs []string, allowUncalibrated bool) error {
	if len(candidates) != len(candidateIDs) {
		return errScoringFailed
	}
	known := make(map[string]struct{}, len(candidateIDs))
	for _, id := range candidateIDs {
		known[id] = struct{}{}
	}
	seen := make(map[string]struct{}, len(candidateIDs))
	calibrated := probabilityStatus == "reference_calibrated"
	if !calibrated && !allowUncalibrated {
		return errScoringFailed
	}
	var probabilitySum float64
	previousScore := math.Inf(1)
	for _, candidate := range candidates {
		if candidate.Model == "" || !finite(candidate.Score) || candidate.Score > previousScore {
			return errScoringFailed
		}
		previousScore = candidate.Score
		if _, ok := known[candidate.Model]; !ok {
			return errScoringFailed
		}
		if _, ok := seen[candidate.Model]; ok {
			return errScoringFailed
		}
		seen[candidate.Model] = struct{}{}
		if calibrated {
			if candidate.Probability == nil || !finite(*candidate.Probability) || *candidate.Probability < 0 || *candidate.Probability > 1 {
				return errScoringFailed
			}
			probabilitySum += *candidate.Probability
		} else if candidate.Probability != nil {
			return errScoringFailed
		}
	}
	if len(seen) != len(known) {
		return errScoringFailed
	}
	if calibrated && (topProbability == nil || !finite(*topProbability) || *topProbability < 0 || *topProbability > 1 || math.Abs(probabilitySum-1) > 1e-9 || candidates[0].Probability == nil || math.Abs(*topProbability-*candidates[0].Probability) > 1e-12) {
		return errScoringFailed
	}
	return nil
}

func readPackageContract(dir string) ([]string, bool, error) {
	bankData, err := os.ReadFile(filepath.Join(dir, dubiaspackage.BankName))
	if err != nil {
		return nil, false, errInvalidPackage
	}
	var bank struct {
		Models []struct {
			ID string `json:"id"`
		} `json:"models"`
	}
	if err := json.Unmarshal(bankData, &bank); err != nil || len(bank.Models) != dubiaspackage.ExpectedCandidates {
		return nil, false, errInvalidPackage
	}
	ids := make([]string, len(bank.Models))
	seen := make(map[string]struct{}, len(ids))
	for index, model := range bank.Models {
		if model.ID == "" {
			return nil, false, errInvalidPackage
		}
		if _, ok := seen[model.ID]; ok {
			return nil, false, errInvalidPackage
		}
		seen[model.ID] = struct{}{}
		ids[index] = model.ID
	}
	manifestData, err := os.ReadFile(filepath.Join(dir, dubiaspackage.ManifestName))
	if err != nil {
		return nil, false, errInvalidPackage
	}
	var manifest struct {
		Calibration string `json:"calibration"`
	}
	if err := json.Unmarshal(manifestData, &manifest); err != nil {
		return nil, false, errInvalidPackage
	}
	switch manifest.Calibration {
	case "embedded in pinned detector; SDK self-test required":
		return ids, false, nil
	case "uncalibrated ranking explicitly approved":
		return ids, true, nil
	default:
		return nil, false, errInvalidPackage
	}
}

func toSDKOutputs(outputs []Output) []lmfpd.Output {
	converted := make([]lmfpd.Output, len(outputs))
	for index, output := range outputs {
		converted[index] = lmfpd.Output{Text: output.Text, ExpectedCount: output.ExpectedCount}
	}
	return converted
}

func writeFailure(writer io.Writer, packageID, code string) error {
	return EncodeResponse(writer, Response{
		PackageID: packageID, Status: statusFailed, Candidates: []Candidate{}, Diagnostics: []Diagnostic{}, ErrorCode: code,
	})
}

func errorCode(err error) string {
	switch {
	case errors.Is(err, errInvalidProtocol):
		return "invalid_protocol"
	case errors.Is(err, errInvalidPackage):
		return "invalid_package"
	default:
		return "scoring_failed"
	}
}

func isDigest(value string) bool {
	if len(value) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func finite(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0)
}

func FingerprintScoreCommand(ctx context.Context, reader io.Reader, writer io.Writer, env []string) error {
	if len(env) != 2 || env[0] == "" || env[1] == "" {
		return writeFailure(writer, "", "invalid_package")
	}
	return Handle(ctx, reader, writer, Config{PackageDir: env[0], PackageDigest: env[1], Timeout: ScoreTimeout})
}

func IsFailure(response Response) bool {
	return response.Status == statusFailed
}

func AllowedEnvironment(packageDir, packageDigest string) []string {
	return []string{"RELAYGAUGE_FINGERPRINT_PACKAGE_DIR=" + packageDir, "RELAYGAUGE_FINGERPRINT_PACKAGE_DIGEST=" + packageDigest}
}

func ParseEnvironment(environ []string) (string, string) {
	var packageDir, packageDigest string
	for _, item := range environ {
		key, value, ok := strings.Cut(item, "=")
		if !ok {
			continue
		}
		switch key {
		case "RELAYGAUGE_FINGERPRINT_PACKAGE_DIR":
			packageDir = value
		case "RELAYGAUGE_FINGERPRINT_PACKAGE_DIGEST":
			packageDigest = value
		}
	}
	return packageDir, packageDigest
}
