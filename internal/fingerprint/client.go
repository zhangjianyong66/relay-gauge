package fingerprint

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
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

func PackageCandidates(packageDir string) ([]string, bool, error) {
	return readPackageContract(packageDir)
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
	executable := client.Executable
	if executable == "" {
		executable, err = os.Executable()
		if err != nil {
			return Response{}, errScoringFailed
		}
	}
	timeout := client.Timeout
	if timeout <= 0 || timeout > ScoreTimeout {
		timeout = ScoreTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	command := exec.CommandContext(ctx, executable, "fingerprint-score")
	command.Env = AllowedEnvironment(client.PackageDir, client.PackageDigest)
	command.Stdin = bytes.NewReader(request)
	output := &limitedBuffer{limit: MaxOutputBytes}
	command.Stdout = output
	command.Stderr = io.Discard
	if err := command.Run(); err != nil {
		return Response{}, errScoringFailed
	}
	response, err := decodeResponse(output.Bytes())
	if err != nil || response.PackageID != input.PackageID || response.ProtocolVersion != ProtocolVersion {
		return Response{}, errInvalidResponse
	}
	if err := validateResponse(response, candidateIDs, allowUncalibrated); err != nil {
		return Response{}, errInvalidResponse
	}
	return response, nil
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
		if response.ErrorCode == "" || len(response.Candidates) != 0 || response.ValidAnswerCount != 0 || len(response.Diagnostics) != 0 {
			return errInvalidResponse
		}
		return nil
	}
	if response.ValidAnswerCount < 0 || response.ValidAnswerCount > ExpectedAnswers || len(response.Diagnostics) != ExpectedAnswers {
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
	bytes.Buffer
	limit int
	over  bool
}

func (buffer *limitedBuffer) Write(data []byte) (int, error) {
	if buffer.Len()+len(data) > buffer.limit {
		buffer.over = true
		return 0, io.ErrShortBuffer
	}
	return buffer.Buffer.Write(data)
}
