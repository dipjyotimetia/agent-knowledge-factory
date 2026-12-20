-- A live model trial works in turns (model-runner/4): each turn is one model
-- call and reserves before it is made, up to MaxModelTurns (4) per run of the
-- trial, and a trial may be run once more on resume. The attempt bound widens
-- from 2 to 2 x 4. Widening a check is additive: a release that still reserves
-- at most twice keeps working while this one rolls out.
ALTER TABLE execution_reservations
    DROP CONSTRAINT execution_reservations_attempt_check,
    ADD CONSTRAINT execution_reservations_attempt_check CHECK (attempt BETWEEN 1 AND 8);
