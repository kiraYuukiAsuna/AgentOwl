CREATE TABLE lark_collector_auth (
  connector_id uuid PRIMARY KEY REFERENCES configs(id) ON DELETE CASCADE,
  id uuid NOT NULL UNIQUE,
  actor_id uuid NOT NULL,
  app_id text NOT NULL,
  status text NOT NULL CHECK (status IN ('starting','waiting','ready','failed')),
  login_link text NOT NULL DEFAULT '',
  expires_at timestamptz,
  user_name text NOT NULL DEFAULT '',
  detail text NOT NULL DEFAULT ''
);
