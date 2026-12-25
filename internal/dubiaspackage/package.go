package dubiaspackage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Ikaleio/dubias/sdk/go"
)

const (
	SourceCommit          = "567fb2bf8c381a30f5871a7311babc1530cb7492"
	SDKVersion            = "v0.4.1-0.20261222115550-567fb2bf8c38"
	ExpectedCandidates    = 89
	ManifestName          = "manifest.json"
	LicenseName           = "LICENSE-DUBIAS"
	BankName              = "unified_bank.json"
	DetectorName          = "shared_detector.bin"
	QuestionsName         = "questions.json"
	SourceBankSHA256      = "1968cc40427d4f6b437c7630975fe60e58eb010bd53ae15e325bf34eaaae7899"
	SourceDetectorSHA256  = "3910a6041914fdcee18b55bbd7e210a1d59164087365d81e934023549a8b0a82"
	SourceReferenceSHA256 = "d3d749df723de233549c136d1d7457de48daa812f30bc11455bb82a231a8dba5"
)

var packageFiles = []string{BankName, DetectorName, QuestionsName, ManifestName, LicenseName}

type candidate struct {
	ID            string `json:"id"`
	DisplayName   string `json:"display_name"`
	Family        string `json:"family"`
	FamilyName    string `json:"family_name"`
	ResponseCount int    `json:"response_count"`
}

type sourceRecord struct {
	Channel            string   `json:"channel"`
	RequestModel       string   `json:"request_model,omitempty"`
	Format             string   `json:"format,omitempty"`
	ReasoningEffort    string   `json:"reasoning_effort,omitempty"`
	MaxTokens          *int     `json:"max_tokens,omitempty"`
	ResponseModels     []string `json:"response_models,omitempty"`
	ActualChannels     []string `json:"actual_channels,omitempty"`
	ActualModels       []string `json:"actual_response_models,omitempty"`
	CreatedAt          string   `json:"created_at,omitempty"`
	FirstSampleAt      string   `json:"first_sample_at,omitempty"`
	LastSampleAt       string   `json:"last_sample_at,omitempty"`
	SampleTimeMissing  int      `json:"sample_time_missing"`
	SampleCount        int      `json:"sample_count"`
	Successful         int      `json:"successful"`
	Failed             int      `json:"failed"`
	Missing            *int     `json:"missing"`
	MissingInformation string   `json:"missing_information"`
}

type candidateProvenance struct {
	ID            string         `json:"id"`
	ResponseCount int            `json:"response_count"`
	Sources       []sourceRecord `json:"sources"`
}

type samplingConfig struct {
	QuestionCount   int    `json:"question_count"`
	ResponseFormat  string `json:"response_format"`
	ReasoningEffort string `json:"reasoning_effort"`
	ServiceTier     string `json:"service_tier"`
	MaxOutputTokens int    `json:"max_output_tokens"`
	Stream          bool   `json:"stream"`
	Store           bool   `json:"store"`
}

type manifest struct {
	Schema                string                `json:"schema"`
	SourceRepository      string                `json:"source_repository"`
	Attribution           string                `json:"attribution"`
	SourceCommit          string                `json:"source_commit"`
	SourceBankSHA256      string                `json:"source_bank_sha256"`
	SourceDetectorSHA256  string                `json:"source_detector_sha256"`
	SourceReferenceSHA256 string                `json:"source_reference_sha256"`
	SDKModule             string                `json:"sdk_module"`
	SDKVersion            string                `json:"sdk_version"`
	Builder               string                `json:"builder"`
	BuiltAt               string                `json:"built_at"`
	CandidateCount        int                   `json:"candidate_count"`
	CandidateOrderSHA256  string                `json:"candidate_order_sha256"`
	QuestionCount         int                   `json:"question_count"`
	Sampling              samplingConfig        `json:"sampling_config"`
	DetectorSchema        string                `json:"detector_schema"`
	IndexSHA256           string                `json:"index_sha256"`
	DetectorSHA256        string                `json:"detector_sha256"`
	QuestionsSHA256       string                `json:"questions_sha256"`
	BuilderSHA256         string                `json:"builder_sha256"`
	Calibration           string                `json:"calibration"`
	Trust                 string                `json:"trust"`
	Reviewer              string                `json:"reviewer"`
	ReviewConclusion      string                `json:"review_conclusion"`
	CandidateProvenance   []candidateProvenance `json:"candidate_provenance"`
	KnownProvenanceLimit  string                `json:"known_provenance_limit"`
}

type bankInput struct {
	BuiltAt string `json:"built_at"`
	Models  []struct {
		ID            string `json:"id"`
		DisplayName   string `json:"display_name"`
		Family        string `json:"family"`
		FamilyName    string `json:"family_name"`
		ResponseCount int    `json:"response_count"`
	} `json:"models"`
}

type rawReference struct {
	CreatedAt string `json:"created_at"`
	Model     struct {
		ID string `json:"id"`
	} `json:"model"`
	Source struct {
		Channel string `json:"channel"`
	} `json:"source"`
	Request struct {
		Model           string   `json:"model"`
		Format          string   `json:"format"`
		ReasoningEffort string   `json:"reasoning_effort"`
		MaxTokens       *int     `json:"max_tokens"`
		ResponseModels  []string `json:"response_models"`
	} `json:"request"`
	Samples []struct {
		ExpectedCount int    `json:"expected_count"`
		Text          string `json:"text"`
		FinishedAt    string `json:"finished_at"`
		Channel       string `json:"actual_channel"`
		Model         string `json:"response_model"`
	} `json:"samples"`
}

//go:embed package.go questions.go upstream-LICENSE
var builderSources embed.FS

func builderDigest() string {
	contents := make([]byte, 0)
	for _, name := range []string{"package.go", "questions.go", "upstream-LICENSE"} {
		data, err := builderSources.ReadFile(name)
		if err != nil {
			panic(err)
		}
		contents = append(contents, []byte(name+"\x00")...)
		contents = append(contents, data...)
	}
	return digest(contents)
}

func compactBank(raw []byte) ([]byte, error) {
	var source bankInput
	if err := json.Unmarshal(raw, &source); err != nil {
		return nil, fmt.Errorf("decode reference bank: %w", err)
	}
	if strings.TrimSpace(source.BuiltAt) == "" || len(source.Models) == 0 {
		return nil, errors.New("reference bank is missing build time or candidates")
	}
	models := make([]candidate, 0, len(source.Models))
	seen := make(map[string]struct{}, len(source.Models))
	for _, model := range source.Models {
		if model.ID == "" || model.DisplayName == "" || model.Family == "" || model.FamilyName == "" || model.ResponseCount <= 0 {
			return nil, errors.New("reference bank contains incomplete candidate metadata")
		}
		if _, ok := seen[model.ID]; ok {
			return nil, fmt.Errorf("reference bank contains duplicate candidate %q", model.ID)
		}
		seen[model.ID] = struct{}{}
		models = append(models, candidate(model))
	}
	return json.Marshal(struct {
		BuiltAt string      `json:"built_at"`
		Models  []candidate `json:"models"`
	}{BuiltAt: source.BuiltAt, Models: models})
}

func readProvenance(path string, candidates []candidate) ([]candidateProvenance, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, errors.New("cannot read the pinned reference metadata")
	}
	defer file.Close()
	known := make(map[string]int, len(candidates))
	for index, item := range candidates {
		known[item.ID] = index
	}
	result := make([]candidateProvenance, len(candidates))
	for index, item := range candidates {
		result[index].ID = item.ID
		result[index].ResponseCount = item.ResponseCount
	}
	decoder := json.NewDecoder(file)
	for line := 1; ; line++ {
		var record rawReference
		if err := decoder.Decode(&record); err == io.EOF {
			break
		} else if err != nil {
			return nil, fmt.Errorf("cannot parse pinned reference metadata at record %d", line)
		}
		index, ok := known[record.Model.ID]
		if !ok {
			return nil, fmt.Errorf("reference record %d names unknown candidate", line)
		}
		source := sourceRecord{
			Channel:      record.Source.Channel,
			RequestModel: record.Request.Model, Format: record.Request.Format,
			ReasoningEffort: record.Request.ReasoningEffort, MaxTokens: record.Request.MaxTokens,
			ResponseModels: append([]string(nil), record.Request.ResponseModels...),
			CreatedAt:      record.CreatedAt, SampleCount: len(record.Samples),
		}
		for _, sample := range record.Samples {
			if sample.FinishedAt == "" {
				source.SampleTimeMissing++
			}
			minimum := (sample.ExpectedCount*55 + 99) / 100
			if minimum < 80 {
				minimum = 80
			}
			if len(lmfpd.ParseNumbers(sample.Text)) >= minimum {
				source.Successful++
				if sample.FinishedAt != "" {
					if source.FirstSampleAt == "" || sample.FinishedAt < source.FirstSampleAt {
						source.FirstSampleAt = sample.FinishedAt
					}
					if source.LastSampleAt == "" || sample.FinishedAt > source.LastSampleAt {
						source.LastSampleAt = sample.FinishedAt
					}
				}
			} else {
				source.Failed++
			}
			if sample.Channel != "" {
				source.ActualChannels = appendUnique(source.ActualChannels, sample.Channel)
			}
			if sample.Model != "" {
				source.ActualModels = appendUnique(source.ActualModels, sample.Model)
			}
		}
		sort.Strings(source.ActualChannels)
		sort.Strings(source.ActualModels)
		source.MissingInformation = "expected challenge membership and failed or superseded attempts are not preserved in the unified reference file"
		result[index].Sources = append(result[index].Sources, source)
	}
	for index := range result {
		successful := 0
		for _, source := range result[index].Sources {
			successful += source.Successful
		}
		if len(result[index].Sources) == 0 || successful != candidates[index].ResponseCount {
			return nil, fmt.Errorf("reference samples do not match candidate %q response count", candidates[index].ID)
		}
		sort.Slice(result[index].Sources, func(left, right int) bool {
			return provenanceKey(result[index].Sources[left]) < provenanceKey(result[index].Sources[right])
		})
	}
	return result, nil
}

func provenanceKey(source sourceRecord) string {
	return strings.Join([]string{source.Channel, source.RequestModel, source.Format, source.ReasoningEffort, source.CreatedAt}, "\x00")
}

func appendUnique(values []string, value string) []string {
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

func Build(sourceDir, outputDir, reviewer string) (string, error) {
	if strings.TrimSpace(reviewer) == "" {
		return "", errors.New("reviewer is required")
	}
	if filepath.Clean(sourceDir) == filepath.Clean(outputDir) {
		return "", errors.New("output directory must differ from source directory")
	}
	bankBytes, err := os.ReadFile(filepath.Join(sourceDir, BankName))
	if err != nil {
		return "", errors.New("cannot read pinned upstream bank")
	}
	detectorBytes, err := os.ReadFile(filepath.Join(sourceDir, DetectorName))
	if err != nil {
		return "", errors.New("cannot read pinned upstream detector")
	}
	if digest(bankBytes) != SourceBankSHA256 || digest(detectorBytes) != SourceDetectorSHA256 {
		return "", errors.New("source files do not match the pinned Dubias snapshot")
	}
	referenceBytes, err := os.ReadFile(filepath.Join(sourceDir, "unified_reference.jsonl"))
	if err != nil {
		return "", errors.New("cannot read pinned upstream reference metadata")
	}
	if digest(referenceBytes) != SourceReferenceSHA256 {
		return "", errors.New("source reference file does not match the pinned Dubias snapshot")
	}
	compact, err := compactBank(bankBytes)
	if err != nil {
		return "", err
	}
	var compactInput struct {
		Models []candidate `json:"models"`
	}
	if err := json.Unmarshal(compact, &compactInput); err != nil {
		return "", err
	}
	if len(compactInput.Models) != ExpectedCandidates {
		return "", fmt.Errorf("candidate count is %d, want %d", len(compactInput.Models), ExpectedCandidates)
	}
	if _, err := lmfpd.Load(context.Background(), lmfpd.LoadOptions{Sources: []string{sourceDir}}); err != nil {
		return "", errors.New("pinned SDK rejects source package")
	}
	provenance, err := readProvenance(filepath.Join(sourceDir, "unified_reference.jsonl"), compactInput.Models)
	if err != nil {
		return "", err
	}
	if err := os.Mkdir(outputDir, 0o755); err != nil {
		return "", errors.New("cannot create a new package directory")
	}
	if err := os.WriteFile(filepath.Join(outputDir, BankName), compact, 0o444); err != nil {
		return "", errors.New("cannot write compact reference index")
	}
	if err := os.WriteFile(filepath.Join(outputDir, DetectorName), detectorBytes, 0o444); err != nil {
		return "", errors.New("cannot write pinned detector")
	}
	if err := os.WriteFile(filepath.Join(outputDir, QuestionsName), questionsJSON, 0o444); err != nil {
		return "", errors.New("cannot write fixed question set")
	}
	licenseBytes, err := builderSources.ReadFile("upstream-LICENSE")
	if err != nil {
		return "", errors.New("cannot read pinned upstream license")
	}
	if err := os.WriteFile(filepath.Join(outputDir, LicenseName), licenseBytes, 0o444); err != nil {
		return "", errors.New("cannot write upstream license")
	}
	metadata := manifest{
		Schema: "relaygauge-dubias-package-v1", SourceRepository: "Ikaleio/dubias",
		Attribution:      "Dubias repository and reference data are distributed under the MIT License; copyright 2026 xqy2006; retain the upstream license and attribution; Dubias acknowledges xqy2006/ModelTrace for algorithm ideas and part of the original data",
		SourceCommit:     SourceCommit,
		SourceBankSHA256: SourceBankSHA256, SourceDetectorSHA256: SourceDetectorSHA256, SourceReferenceSHA256: SourceReferenceSHA256,
		SDKModule: "github.com/Ikaleio/dubias/sdk/go", SDKVersion: SDKVersion,
		Builder: "relaygauge/cmd/dubias-package", BuiltAt: compactInput.Models[0].ID,
		CandidateCount: len(compactInput.Models), CandidateOrderSHA256: candidateOrderDigest(compactInput.Models),
		QuestionCount: 3, Sampling: samplingConfig{
			QuestionCount: 3, ResponseFormat: "responses", ReasoningEffort: "low",
			ServiceTier: "default", MaxOutputTokens: 4096, Stream: true, Store: false,
		},
		DetectorSchema: "shared-detector-v2",
		IndexSHA256:    digest(compact), DetectorSHA256: digest(detectorBytes), QuestionsSHA256: digest(questionsJSON),
		BuilderSHA256:        builderDigest(),
		Calibration:          "embedded in pinned detector; SDK self-test required",
		Trust:                "MIT-licensed for use and redistribution with the upstream license and attribution retained; production enablement is not approved",
		Reviewer:             reviewer,
		ReviewConclusion:     "the pinned Dubias repository declares the MIT License and includes the reference data without a separate data license or redistribution restriction; use and redistribution are permitted under MIT with the upstream copyright and license retained; production enablement remains separately unapproved",
		CandidateProvenance:  provenance,
		KnownProvenanceLimit: "the reference bank retains successful enrolled answers only; missing timestamps, failed attempts, and archive receipts cannot be reconstructed from this snapshot",
	}
	var source bankInput
	if err := json.Unmarshal(bankBytes, &source); err != nil {
		return "", err
	}
	metadata.BuiltAt = source.BuiltAt
	manifestBytes, err := json.MarshalIndent(metadata, "", "  ")
	if err != nil {
		return "", err
	}
	manifestBytes = append(manifestBytes, '\n')
	if err := os.WriteFile(filepath.Join(outputDir, ManifestName), manifestBytes, 0o444); err != nil {
		return "", errors.New("cannot write package manifest")
	}
	if err := os.Chmod(outputDir, 0o555); err != nil {
		return "", errors.New("cannot make package directory read-only")
	}
	if err := SelfTest(sourceDir, outputDir); err != nil {
		return "", err
	}
	return PackageDigest(outputDir)
}

func SelfTest(sourceDir, packageDir string) error {
	full, err := lmfpd.Load(context.Background(), lmfpd.LoadOptions{Sources: []string{sourceDir}})
	if err != nil {
		return errors.New("SDK could not load complete source package")
	}
	compact, err := lmfpd.Load(context.Background(), lmfpd.LoadOptions{Sources: []string{packageDir}})
	if err != nil {
		return errors.New("SDK could not load compact package")
	}
	if full.BuiltAt() != compact.BuiltAt() {
		return errors.New("complete and compact package build times differ")
	}
	outputs := deterministicOutputs()
	fullAnalysis, err := full.Analyze(outputs, true)
	if err != nil {
		return fmt.Errorf("score with complete package: %w", err)
	}
	compactAnalysis, err := compact.Analyze(outputs, true)
	if err != nil {
		return fmt.Errorf("score with compact package: %w", err)
	}
	fullJSON, err := json.Marshal(fullAnalysis)
	if err != nil {
		return err
	}
	compactJSON, err := json.Marshal(compactAnalysis)
	if err != nil {
		return err
	}
	if !bytes.Equal(fullJSON, compactJSON) {
		return errors.New("complete and compact package scores differ")
	}
	var metadata manifest
	data, err := os.ReadFile(filepath.Join(packageDir, ManifestName))
	if err != nil || json.Unmarshal(data, &metadata) != nil {
		return errors.New("SDK self-test requires a package manifest")
	}
	want := "reference_calibrated"
	switch metadata.Calibration {
	case "embedded in pinned detector; SDK self-test required":
	case "uncalibrated ranking explicitly approved":
		if !withoutCalibration(packageDir) {
			return errors.New("ranking-only package must omit calibration and its binding")
		}
		want = "unavailable"
	default:
		return errors.New("unsupported package calibration policy")
	}
	if fullAnalysis.Decision != "scored" || fullAnalysis.ProbabilityStatus != want || len(fullAnalysis.Results) != ExpectedCandidates {
		return fmt.Errorf("SDK self-test ranking does not match the manifest (decision=%s, calibration=%s, candidates=%d)", fullAnalysis.Decision, fullAnalysis.ProbabilityStatus, len(fullAnalysis.Results))
	}
	return nil
}

func withoutCalibration(dir string) bool {
	data, err := os.ReadFile(filepath.Join(dir, DetectorName))
	if err != nil || len(data) < 4 {
		return false
	}
	size := int(binary.LittleEndian.Uint32(data))
	var header struct {
		Calibration *json.RawMessage `json:"calibration"`
		Digest      *json.RawMessage `json:"calibration_sha256"`
	}
	return size > 0 && size <= len(data)-4 && json.Unmarshal(data[4:4+size], &header) == nil && header.Calibration == nil && header.Digest == nil
}

func deterministicOutputs() []lmfpd.Output {
	answers := make([]lmfpd.Output, 3)
	for answer := range answers {
		var text strings.Builder
		for number := 0; number < 296+answer*7; number++ {
			value := pseudoRandomNumber(number, answer)
			fmt.Fprintf(&text, "%d ", value)
		}
		answers[answer] = lmfpd.Output{Text: text.String(), ExpectedCount: 296 + answer*7}
	}
	return answers
}

func pseudoRandomNumber(index, answer int) int {
	state := uint32(0x9e3779b9 + uint32(answer)*0x85ebca6b)
	for range index + 1 {
		state ^= state << 13
		state ^= state >> 17
		state ^= state << 5
	}
	if index%2 == 0 {
		return int(state%160) + 1
	}
	return int(state%160) + 196
}

func PackageDigest(dir string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", errors.New("cannot inspect package directory")
	}
	if len(entries) != len(packageFiles) {
		return "", errors.New("package directory contains missing or unexpected entries")
	}
	expectedNames := append([]string(nil), packageFiles...)
	sort.Strings(expectedNames)
	for index, entry := range entries {
		if entry.Name() != expectedNames[index] || !entry.Type().IsRegular() {
			return "", errors.New("package directory contains missing, unexpected, or non-regular entries")
		}
	}
	hash := sha256.New()
	for _, name := range packageFiles {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return "", fmt.Errorf("cannot read package file %s", name)
		}
		fmt.Fprintf(hash, "%s\x00%d\x00", name, len(data))
		hash.Write(data)
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func Verify(dir, trustedDigest string, runSelfTest bool) error {
	if len(trustedDigest) != sha256.Size*2 {
		return errors.New("independently trusted package digest is required")
	}
	actual, err := PackageDigest(dir)
	if err != nil {
		return err
	}
	if !strings.EqualFold(actual, trustedDigest) {
		return errors.New("package does not match independently trusted digest")
	}
	var metadata manifest
	manifestBytes, err := os.ReadFile(filepath.Join(dir, ManifestName))
	if err != nil {
		return errors.New("cannot read package manifest")
	}
	if err := json.Unmarshal(manifestBytes, &metadata); err != nil {
		return errors.New("cannot parse package manifest")
	}
	if metadata.Schema != "relaygauge-dubias-package-v1" || metadata.SourceRepository != "Ikaleio/dubias" || metadata.SourceCommit != SourceCommit ||
		metadata.SDKModule != "github.com/Ikaleio/dubias/sdk/go" || metadata.SDKVersion != SDKVersion || metadata.DetectorSchema != "shared-detector-v2" ||
		metadata.SourceBankSHA256 != SourceBankSHA256 || metadata.SourceDetectorSHA256 != SourceDetectorSHA256 || metadata.SourceReferenceSHA256 != SourceReferenceSHA256 ||
		metadata.CandidateCount != ExpectedCandidates || metadata.QuestionCount != 3 || metadata.Sampling.QuestionCount != 3 ||
		metadata.Sampling.ResponseFormat != "responses" || metadata.Sampling.ReasoningEffort != "low" || metadata.Sampling.ServiceTier != "default" ||
		metadata.Sampling.MaxOutputTokens != 4096 || !metadata.Sampling.Stream || metadata.Sampling.Store {
		return errors.New("package manifest has an unsupported source, schema, or SDK version")
	}
	bankBytes, err := os.ReadFile(filepath.Join(dir, BankName))
	if err != nil {
		return errors.New("cannot read compact reference index")
	}
	detectorBytes, err := os.ReadFile(filepath.Join(dir, DetectorName))
	if err != nil {
		return errors.New("cannot read pinned detector")
	}
	questionsBytes, err := os.ReadFile(filepath.Join(dir, QuestionsName))
	if err != nil {
		return errors.New("cannot read fixed question set")
	}
	licenseBytes, err := os.ReadFile(filepath.Join(dir, LicenseName))
	if err != nil || !bytes.Equal(licenseBytes, mustReadUpstreamLicense()) {
		return errors.New("package does not contain the pinned upstream license")
	}
	if digest(bankBytes) != metadata.IndexSHA256 || digest(detectorBytes) != metadata.DetectorSHA256 || digest(questionsBytes) != metadata.QuestionsSHA256 {
		return errors.New("package file digest does not match its manifest")
	}
	var bank struct {
		Models []candidate `json:"models"`
	}
	if err := json.Unmarshal(bankBytes, &bank); err != nil || len(bank.Models) != ExpectedCandidates {
		return errors.New("package index does not contain the fixed candidate set")
	}
	if candidateOrderDigest(bank.Models) != metadata.CandidateOrderSHA256 {
		return errors.New("package candidate order or response counts do not match the manifest")
	}
	if len(metadata.CandidateProvenance) != len(bank.Models) {
		return errors.New("package provenance does not cover the fixed candidate set")
	}
	for index, item := range bank.Models {
		provenance := metadata.CandidateProvenance[index]
		if provenance.ID != item.ID || provenance.ResponseCount != item.ResponseCount || len(provenance.Sources) == 0 {
			return errors.New("package provenance does not match candidate order or response counts")
		}
	}
	var questions []question
	if err := json.Unmarshal(questionsBytes, &questions); err != nil || len(questions) != 3 {
		return errors.New("package does not contain the fixed question set")
	}
	if metadata.BuilderSHA256 != builderDigest() {
		return errors.New("package was built by a different or modified builder")
	}
	if !allReadOnly(dir) {
		return errors.New("package contains a writable file")
	}
	if runSelfTest {
		if err := SelfTest(dir, dir); err != nil {
			return err
		}
	}
	return nil
}

func mustReadUpstreamLicense() []byte {
	data, err := builderSources.ReadFile("upstream-LICENSE")
	if err != nil {
		panic(err)
	}
	return data
}

func allReadOnly(dir string) bool {
	dirInfo, err := os.Lstat(dir)
	if err != nil || !dirInfo.IsDir() || dirInfo.Mode().Perm()&0o222 != 0 {
		return false
	}
	for _, name := range packageFiles {
		info, err := os.Lstat(filepath.Join(dir, name))
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o222 != 0 {
			return false
		}
	}
	return true
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func candidateOrderDigest(models []candidate) string {
	data, err := json.Marshal(models)
	if err != nil {
		panic(err)
	}
	return digest(data)
}
