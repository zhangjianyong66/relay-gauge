package fingerprint

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"relaygauge/internal/dubiaspackage"
)

var errInvalidResponse = errors.New("invalid fingerprint response")

type Client struct {
	Executable    string
	PackageDir    string
	PackageDigest string
	Timeout       time.Duration
}

func PackageCandidates(packageDir string) (ids []string, calibrated bool, err error) {
	ids, allowUncalibrated, err := readPackageContract(packageDir)
	return ids, err == nil && !allowUncalibrated, err
}

type CandidateMetadata struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
	Family      string `json:"family"`
	FamilyName  string `json:"family_name"`
}

func PackageCandidateMetadata(packageDir string) ([]CandidateMetadata, error) {
	data, err := os.ReadFile(filepath.Join(packageDir, dubiaspackage.BankName))
	if err != nil {
		return nil, errInvalidPackage
	}
	var bank struct {
		Models []CandidateMetadata `json:"models"`
	}
	if json.Unmarshal(data, &bank) != nil || len(bank.Models) != dubiaspackage.ExpectedCandidates {
		return nil, errInvalidPackage
	}
	seen := make(map[string]struct{}, len(bank.Models))
	for _, candidate := range bank.Models {
		if candidate.ID == "" || candidate.DisplayName == "" || candidate.Family == "" || candidate.FamilyName == "" {
			return nil, errInvalidPackage
		}
		if _, ok := seen[candidate.ID]; ok {
			return nil, errInvalidPackage
		}
		seen[candidate.ID] = struct{}{}
	}
	return bank.Models, nil
}

func (client Client) Score(ctx context.Context, input Input) (Response, error) {
	if err := validateInput(input); err != nil || input.PackageID != client.PackageDigest || client.PackageDir == "" || !isDigest(client.PackageDigest) {
		return Response{}, errInvalidProtocol
	}
	actualDigest, err := dubiaspackage.PackageDigest(client.PackageDir)
	if err != nil || actualDigest != client.PackageDigest {
		return Response{}, errInvalidPackage
	}
	candidateIDs, allowUncalibrated, err := readPackageContract(client.PackageDir)
	if err != nil {
		return Response{}, errInvalidPackage
	}
	request, err := json.Marshal(input)
	if err != nil || len(request) > MaxInputBytes {
		return Response{}, errInvalidProtocol
	}
	output, err := client.run(ctx, "fingerprint-score", request, MaxOutputBytes)
	if err != nil {
		return Response{}, err
	}
	response, err := decodeResponse(output)
	if err != nil || response.PackageID != input.PackageID || response.ProtocolVersion != ProtocolVersion {
		return Response{}, errInvalidResponse
	}
	if err := validateResponse(response, candidateIDs, allowUncalibrated); err != nil {
		return Response{}, errInvalidResponse
	}
	return response, nil
}

func (client Client) Verify(ctx context.Context) error {
	if client.PackageDir == "" || !isDigest(client.PackageDigest) {
		return errInvalidPackage
	}
	output, err := client.run(ctx, "fingerprint-verify", nil, len(client.PackageDigest))
	if err != nil || string(output) != client.PackageDigest {
		return errInvalidPackage
	}
	return nil
}

func FingerprintVerifyCommand() error {
	dir, digest := ParseEnvironment(os.Environ())
	os.Clearenv()
	if dir == "" || !isDigest(digest) || dubiaspackage.Verify(dir, digest, true) != nil {
		return errInvalidPackage
	}
	_, err := io.WriteString(os.Stdout, digest)
	return err
}

func (client Client) run(ctx context.Context, mode string, request []byte, limit int) ([]byte, error) {
	executable := client.Executable
	if executable == "" {
		var err error
		executable, err = os.Executable()
		if err != nil {
			return nil, errScoringFailed
		}
	}
	timeout := client.Timeout
	if timeout <= 0 || timeout > ScoreTimeout {
		timeout = ScoreTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	command := exec.CommandContext(ctx, executable, mode)
	command.Env = AllowedEnvironment(client.PackageDir, client.PackageDigest)
	command.Stdin = bytes.NewReader(request)
	output := &limitedBuffer{limit: limit, cancel: cancel}
	command.Stdout = output
	command.Stderr = io.Discard
	if err := command.Run(); err != nil || ctx.Err() != nil {
		return nil, errScoringFailed
	}
	return output.data.Bytes(), nil
}

func decodeResponse(data []byte) (Response, error) {
	if len(data) == 0 || len(data) > MaxOutputBytes {
		return Response{}, errInvalidResponse
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var response Response
	if err := decoder.Decode(&response); err != nil {
		return Response{}, errInvalidResponse
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return Response{}, errInvalidResponse
	}
	return response, nil
}

func validateResponse(response Response, candidateIDs []string, allowUncalibrated bool) error {
	if response.Status != statusScored && response.Status != statusInsufficient && response.Status != statusNotModel && response.Status != statusFailed {
		return errInvalidResponse
	}
	if response.Status == statusFailed {
		switch response.ErrorCode {
		case "invalid_protocol", "invalid_package", "scoring_failed", "unexpected_decision":
		default:
			return errInvalidResponse
		}
		if len(response.Candidates) != 0 || response.ValidAnswerCount != 0 || len(response.Diagnostics) != 0 || response.Probability != nil || response.ProbabilityStatus != "" {
			return errInvalidResponse
		}
		return nil
	}
	if response.ErrorCode != "" || response.ValidAnswerCount < 0 || response.ValidAnswerCount > ExpectedAnswers || len(response.Diagnostics) != ExpectedAnswers {
		return errInvalidResponse
	}
	if response.Status != statusScored && len(response.Candidates) != 0 {
		return errInvalidResponse
	}
	if response.Status != statusScored {
		return nil
	}
	if response.ValidAnswerCount != ExpectedAnswers || len(response.Candidates) != len(candidateIDs) {
		return errInvalidResponse
	}
	if err := validateCandidateRanking(response.Candidates, response.Probability, response.ProbabilityStatus, candidateIDs, allowUncalibrated); err != nil {
		return errInvalidResponse
	}
	return nil
}

type limitedBuffer struct {
	data   bytes.Buffer
	limit  int
	cancel context.CancelFunc
}

func (buffer *limitedBuffer) Write(data []byte) (int, error) {
	if buffer.data.Len()+len(data) > buffer.limit {
		buffer.cancel()
		return 0, io.ErrShortBuffer
	}
	return buffer.data.Write(data)
}
