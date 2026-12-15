-- The advisory contradiction probe (internal/governance/probe) caches one
-- model verdict per pair of section texts, judge and prompt version. A pair is
-- named by the content digests of its two sections, smaller first, so the
-- same two texts are never judged twice and an edit to either is a new pair.
-- No text is stored. A verdict is advice for the owner: nothing reads it to
-- serve, rank, withdraw or resolve anything.
CREATE TABLE contradiction_verdicts (
    workspace_id text NOT NULL REFERENCES workspaces (id),
    digest_a text NOT NULL CHECK (digest_a ~ '^[a-f0-9]{64}$'),
    digest_b text NOT NULL CHECK (digest_b ~ '^[a-f0-9]{64}$'),
    judge text NOT NULL CHECK (length(judge) BETWEEN 1 AND 120),
    prompt_version text NOT NULL CHECK (prompt_version ~ '^[a-z0-9.-]{1,40}$'),
    verdict text NOT NULL CHECK (verdict IN ('consistent', 'contradicts', 'unclear')),
    severity text NOT NULL DEFAULT '' CHECK (severity IN ('', 'low', 'medium', 'high')),
    confidence real NOT NULL CHECK (confidence >= 0 AND confidence <= 1),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, digest_a, digest_b, judge, prompt_version),
    CHECK (digest_a < digest_b),
    CHECK ((verdict = 'contradicts') = (severity <> ''))
);
CREATE INDEX contradiction_verdicts_age ON contradiction_verdicts (workspace_id, created_at);

ALTER TABLE contradiction_verdicts ENABLE ROW LEVEL SECURITY;
ALTER TABLE contradiction_verdicts FORCE ROW LEVEL SECURITY;
CREATE POLICY workspace_isolation ON contradiction_verdicts
    USING (workspace_id = current_setting('akf.workspace_id', true))
    WITH CHECK (workspace_id = current_setting('akf.workspace_id', true));
