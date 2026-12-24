-- A release call leaves up to three rows in the audit log, joined by the attempt ID in their detail.
-- This index is what makes the completed one unique: the call and the reconciler of every replica may each try to
-- write it, and the first is kept.
CREATE UNIQUE INDEX audit_log_release_outcome ON audit_log ((detail->>'attempt')) WHERE action = 'release.outcome';

-- The reconciler looks for intents without an outcome every few seconds, in a log that only grows.
CREATE INDEX audit_log_release_intent ON audit_log (id) WHERE action = 'release.intent';
CREATE INDEX audit_log_release_unsettled ON audit_log ((detail->>'attempt')) WHERE action = 'release.unsettled';
