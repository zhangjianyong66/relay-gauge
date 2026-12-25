package relaygauge

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"relaygauge/internal/dubiaspackage"
	"relaygauge/internal/fingerprint"
	"relaygauge/internal/openai"
)

func configuredFingerprintRunner(packageDir, packageDigest string) fingerprintRunner {
	return configuredFingerprintRunnerWithPreflight(packageDir, packageDigest, nil)
}

func configuredFingerprintRunnerWithPreflight(packageDir, packageDigest string, preflight func(fingerprintTask) error) fingerprintRunner {
	return func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
		if err := dubiaspackage.Verify(packageDir, packageDigest, true); err != nil {
			return fingerprintResult{}, errors.New("模型指纹发布包复核失败。")
		}
		if preflight != nil {
			if err := preflight(task); err != nil {
				return fingerprintResult{}, err
			}
		}
		transport, err := stationNodeTransportSnapshot(task.Route.node, task.Relay)
		if err != nil {
			return fingerprintResult{}, err
		}
		var completions []openai.Completion
		target := fingerprintSampleTarget{
			BaseURL:         task.BaseURL,
			Model:           task.Model,
			APIKey:          task.APIKey,
			Transport:       transport,
			Cost:            fingerprintCostSnapshot(task.Price),
			TotalTimeout:    task.Total,
			QuestionTimeout: task.Idle,
		}
		target.Validate = func() error {
			if err := dubiaspackage.Verify(packageDir, packageDigest, false); err != nil {
				return errors.New("模型指纹发布包复核失败。")
			}
			if preflight == nil {
				return nil
			}
			return preflight(task)
		}
		request := func(requestContext context.Context, target fingerprintSampleTarget, challenge fingerprintChallenge) (openai.Completion, error) {
			completion, requestErr := requestFingerprintChallenge(requestContext, target, challenge)
			if requestErr == nil {
				completions = append(completions, completion)
			}
			return completion, requestErr
		}
		result := fingerprintResult{CandidateCount: len(task.Package.Candidates), PackageVersion: task.Package.Version, Questions: make([]fingerprintQuestion, 0, len(fingerprintChallenges))}
		recordQuestion := func(question fingerprintQuestionRecord) {
			result.Questions = append(result.Questions, question.question())
			if task.progress != nil {
				task.progress(result)
			}
		}
		sample := runFingerprintSample(ctx, target, request, fingerprintQuestionRecorderFunc(recordQuestion))
		if sample.Status != "sampled_unscored" || len(completions) != len(fingerprintChallenges) {
			return result, errors.New("模型指纹采样未完成，已停止评分。")
		}
		if err := target.Validate(); err != nil {
			return result, err
		}
		outputs := make([]fingerprint.Output, len(completions))
		for index, completion := range completions {
			outputs[index] = fingerprint.Output{Text: completion.Text, ExpectedCount: fingerprintChallenges[index].ExpectedCount}
		}
		scored, scoreErr := (fingerprint.Client{PackageDir: packageDir, PackageDigest: packageDigest}).Score(ctx, fingerprint.Input{
			ProtocolVersion: fingerprint.ProtocolVersion,
			PackageID:       packageDigest,
			Outputs:         outputs,
		})
		if scoreErr != nil {
			return result, scoreErr
		}
		if scored.Status != "scored" {
			return result, errors.New("模型指纹回答不可评分。")
		}
		result.Ranking = make([]fingerprintCandidate, len(scored.Candidates))
		metadata := make(map[string]fingerprintCandidateMetadata, len(task.Package.Metadata))
		for _, candidate := range task.Package.Metadata {
			metadata[candidate.ID] = candidate
		}
		for index, candidate := range scored.Candidates {
			item := metadata[candidate.Model]
			result.Ranking[index] = fingerprintCandidate{ID: candidate.Model, DisplayName: item.DisplayName, Family: item.Family, FamilyName: item.FamilyName, Rank: index + 1, Score: candidate.Score, Probability: candidate.Probability}
		}
		result.RequestedRank = -1
		for index, candidate := range result.Ranking {
			if candidate.ID == task.Model {
				result.RequestedRank = index + 1
				result.RequestedMatch = "exact"
				break
			}
		}
		if result.RequestedRank < 0 {
			result.RequestedMatch = "not_in_reference"
		}
		if scored.ProbabilityStatus == "reference_calibrated" {
			result.Calibration = "calibrated"
		}
		return result, nil
	}
}

func (s *store) validateFingerprintTask(task fingerprintTask) error {
	if strings.TrimSpace(task.BaseURL) == "" || strings.TrimSpace(task.Model) == "" || task.APIKey == "" {
		return errors.New("模型指纹采样目标已失效。")
	}
	if err := validateGPTModel(task.Model); err != nil {
		return err
	}
	return s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		route, err := s.siteEgressNode(ctx, tx, task.StationID)
		if err != nil {
			return errors.New("模型指纹出站路线已失效。")
		}
		if route.auto != task.Route.auto || route.id != task.Route.id || route.version != task.Route.version {
			return errors.New("模型指纹出站路线已变更。")
		}
		var valid bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM runs r
			JOIN run_groups rg ON rg.run_id=r.id
			JOIN stations s ON s.id=r.station_id
			JOIN station_groups sg ON sg.id=rg.group_id AND sg.station_id=r.station_id
			LEFT JOIN station_generation_settings generation ON generation.station_id=s.id
			WHERE r.id=? AND r.station_id=? AND r.status='success' AND r.html IS NOT NULL
			AND sg.id=? AND sg.active=1 AND r.model=?
			AND COALESCE(generation.base_url,s.base_url)=?
		)`, task.WorkID, task.StationID, task.GroupID, task.Model, task.BaseURL).Scan(&valid)
		if err != nil {
			return err
		}
		if !valid {
			return errors.New("模型指纹采样目标已失效。")
		}
		if task.ID > 0 {
			var cancelled, expired bool
			err := tx.QueryRowContext(ctx, `SELECT c.run_id IS NOT NULL,
				TIMESTAMPDIFF(MICROSECOND,r.started_at,CURRENT_TIMESTAMP(3)) >= r.total_timeout_ms*1000
				FROM model_fingerprint_runs r LEFT JOIN model_fingerprint_cancel_requests c ON c.run_id=r.id
				WHERE r.id=? AND r.accepted_instance=? AND r.status='running' FOR UPDATE`, task.ID, s.instanceID).Scan(&cancelled, &expired)
			if err != nil {
				return err
			}
			if cancelled {
				return context.Canceled
			}
			if expired {
				return context.DeadlineExceeded
			}
		}
		return nil
	})
}

func (question fingerprintQuestionRecord) question() fingerprintQuestion {
	return fingerprintQuestion{
		Number:               question.Sequence,
		ExpectedCount:        question.ExpectedCount,
		MinimumCount:         question.MinimumCount,
		Sent:                 question.Sent,
		Completed:            question.Status == "completed",
		Status:               question.Status,
		ReturnedModel:        valueOrEmpty(question.ResponseModel),
		ResponseModelMissing: question.ResponseModelMissing,
		ResponseModelDiffers: question.ResponseModelDiffers,
		Parsed:               question.ParsedNumbers,
		Scoring:              question.ScoringNumbers,
		DurationMS:           valueOrZero(question.DurationMS),
		InputTokens:          question.InputTokens,
		CachedTokens:         question.CachedTokens,
		TotalTokens:          question.TotalTokens,
		OutputTokens:         question.OutputTokens,
		EstimateUSD:          question.Cost,
		Currency:             question.Currency,
		CostReason:           question.CostReason,
		FailureKind:          question.FailureKind,
		Error:                question.Error,
	}
}

type fingerprintQuestionRecorderFunc func(fingerprintQuestionRecord)

func (recorder fingerprintQuestionRecorderFunc) RecordFingerprintQuestion(record fingerprintQuestionRecord) {
	recorder(record)
}

func fingerprintCostSnapshot(price fingerprintPrice) codexRequestCostSnapshot {
	var snapshot codexRequestCostSnapshot
	if price.Rate != nil {
		snapshot = price.Rate.snapshot()
	}
	snapshot.GroupMultiplier = price.Multiplier
	snapshot.QuoteUpdatedAt = price.QuoteUpdatedAt
	return snapshot
}

func valueOrEmpty(value *string) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(*value)
}

func valueOrZero(value *int64) int64 {
	if value == nil {
		return 0
	}
	return *value
}
