-- Phase 6. An evaluation run can record the gate on a knowledge update and
-- on a publish, in addition to the before and after scores of a proposal.
-- Number 029: 026 and 027 are the connector ACL and webhook migrations.

ALTER TABLE evaluation_runs DROP CONSTRAINT IF EXISTS evaluation_runs_phase_check;
ALTER TABLE evaluation_runs ADD CONSTRAINT evaluation_runs_phase_check
    CHECK (phase IN ('before', 'after', 'update', 'publish'));
