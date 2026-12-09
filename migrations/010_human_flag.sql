-- ADR 0025 item 1: the human.flagged experience event and the human-flag
-- learning candidate kind. Additive only, so the previous release keeps
-- working while this applies: both CHECKs widen, and the new column is
-- nullable and NULL on every row the previous release writes.
--
-- A flag carries an enumerated reason and nothing else: no text column is
-- added, and correction_text stays limited to human.corrected by its own
-- CHECK. No table is added, so no RLS policy or grant changes.
ALTER TABLE experience_events DROP CONSTRAINT experience_events_event_type_check;
ALTER TABLE experience_events ADD CONSTRAINT experience_events_event_type_check CHECK (event_type IN
    ('run.started', 'knowledge.retrieved', 'knowledge.used', 'tool.completed', 'human.corrected', 'human.flagged', 'run.completed'));

ALTER TABLE experience_events ADD COLUMN flag_reason text;
ALTER TABLE experience_events ADD CONSTRAINT experience_events_flag_reason_check CHECK (flag_reason IS NULL OR
    flag_reason IN ('frustration', 're_ask', 'knowledge_wrong', 'knowledge_missing'));
-- A flag has a reason, and only a flag has one.
ALTER TABLE experience_events ADD CONSTRAINT experience_events_flag_reason_type_check CHECK
    ((event_type = 'human.flagged') = (flag_reason IS NOT NULL));

ALTER TABLE learning_candidates DROP CONSTRAINT learning_candidates_kind_check;
ALTER TABLE learning_candidates ADD CONSTRAINT learning_candidates_kind_check CHECK (kind IN ('retrieval-miss',
    'recurring-knowledge-failure', 'human-correction', 'human-flag', 'repeated-tool-misuse', 'drift',
    'procedure-opportunity', 'knowledge-conflict'));
