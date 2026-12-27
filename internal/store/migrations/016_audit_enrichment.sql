-- Enrich the audit trail with structured actor, request, entity and outcome
-- fields. Existing rows keep their data: the new columns default to empty and
-- outcome defaults to 'success' because pre-016 rows were only written after a
-- successful action.
ALTER TABLE admin_audit ADD COLUMN actor_type TEXT NOT NULL DEFAULT '';
ALTER TABLE admin_audit ADD COLUMN actor_role TEXT NOT NULL DEFAULT '';
ALTER TABLE admin_audit ADD COLUMN auth_method TEXT NOT NULL DEFAULT '';
ALTER TABLE admin_audit ADD COLUMN user_agent TEXT NOT NULL DEFAULT '';
ALTER TABLE admin_audit ADD COLUMN entity_type TEXT NOT NULL DEFAULT '';
ALTER TABLE admin_audit ADD COLUMN entity_id TEXT NOT NULL DEFAULT '';
ALTER TABLE admin_audit ADD COLUMN summary TEXT NOT NULL DEFAULT '';
ALTER TABLE admin_audit ADD COLUMN outcome TEXT NOT NULL DEFAULT 'success';
ALTER TABLE admin_audit ADD COLUMN metadata TEXT NOT NULL DEFAULT '';

CREATE INDEX admin_audit_entity ON admin_audit(entity_type, entity_id);
CREATE INDEX admin_audit_ip ON admin_audit(ip);
CREATE INDEX admin_audit_outcome ON admin_audit(outcome);
