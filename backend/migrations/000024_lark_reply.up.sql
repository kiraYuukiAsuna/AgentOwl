ALTER TABLE lark_collector_auth
  ADD COLUMN purpose text NOT NULL DEFAULT 'archive' CHECK (purpose IN ('archive','reply')),
  DROP CONSTRAINT lark_collector_auth_pkey;
ALTER TABLE lark_collector_auth ADD PRIMARY KEY (connector_id, purpose, actor_id);
CREATE UNIQUE INDEX lark_archive_per_connector ON lark_collector_auth(connector_id) WHERE purpose='archive';
