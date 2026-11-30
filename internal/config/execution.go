package config

import (
	"errors"
	"fmt"
	"regexp"
)

// ExecutionReplay configures agent execution replay (KF-35). It is off unless
// enabled. When enabled it is part of the release gate: a candidate is replayed
// against the pinned baseline with the dataset and runner named here, and a
// regression, a forbidden action or a trial that could not be judged rejects
// it. Nothing about it is defaulted silently: a gate with no runner, no dataset
// or no stated threshold for a live runner is a configuration error.
type ExecutionReplay struct {
	Enabled bool `yaml:"enabled"`
	// Dataset is the path of the execution dataset (TaskCaseV1 cases).
	Dataset string `yaml:"dataset"`
	// Runner is fixture, the deterministic policy agent, or model, the opt-in
	// live runner. There is no default.
	Runner string `yaml:"runner"`
	// Repetitions are the paired repetitions. A fixture runner needs one. A model
	// runner needs 2 to 10.
	Repetitions int `yaml:"repetitions"`
	// PassThreshold is the pass rate a case must reach over its repetitions. A
	// model runner must state it. A fixture runner uses 1.
	PassThreshold float64 `yaml:"pass_threshold"`
	// SeedPolicy is none, per-trial or fixed:<n>. It is recorded, and a provider
	// that does not support a seed is reported as not reproducible.
	SeedPolicy string `yaml:"seed_policy"`
	// RequireProof makes execution proof the only way a gap is verified.
	RequireProof bool `yaml:"require_proof"`
}

var replaySeedPattern = regexp.MustCompile(`^(none|per-trial|fixed:[0-9]{1,9})$`)

// Set reports whether any execution replay setting was given.
func (e ExecutionReplay) Set() bool { return e != ExecutionReplay{} }

// Validate checks the settings. The model argument is curation.model.
func (e ExecutionReplay) Validate(model *ModelConfig) error {
	if !e.Enabled {
		if e.RequireProof {
			return errors.New("execution_replay.require_proof needs execution_replay.enabled")
		}
		return nil
	}
	if e.Dataset == "" {
		return errors.New("execution_replay.enabled needs execution_replay.dataset")
	}
	if e.SeedPolicy != "" && !replaySeedPattern.MatchString(e.SeedPolicy) {
		return errors.New("execution_replay.seed_policy must be none, per-trial or fixed:<n>")
	}
	if e.Repetitions < 0 || e.Repetitions > 10 {
		return errors.New("execution_replay.repetitions must be 1 to 10")
	}
	if e.PassThreshold < 0 || e.PassThreshold > 1 {
		return errors.New("execution_replay.pass_threshold must be in (0,1]")
	}
	switch e.Runner {
	case "fixture":
		return nil
	case "model":
		if e.Repetitions < 2 || e.PassThreshold <= 0 {
			return errors.New("a model runner needs execution_replay.repetitions of 2 to 10 and an explicit pass_threshold")
		}
		if model == nil || !model.Enabled || !model.AllowDataTransfer {
			return errors.New("a model runner needs curation.model.enabled and curation.model.allow_data_transfer")
		}
		return nil
	case "":
		return errors.New("execution_replay.enabled needs execution_replay.runner (fixture or model)")
	}
	return fmt.Errorf("execution_replay.runner %q is not fixture or model", e.Runner)
}
