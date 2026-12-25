CREATE TABLE IF NOT EXISTS pull_requests (
  id uuid PRIMARY KEY,
  channel_id text NOT NULL DEFAULT '',
  repository_id text NOT NULL DEFAULT '',
  repository text NOT NULL,
  number integer NOT NULL,
  title text NOT NULL,
  body text NOT NULL DEFAULT '',
  state text NOT NULL DEFAULT 'open',
  author text NOT NULL DEFAULT '',
  head_ref text NOT NULL DEFAULT '',
  base_ref text NOT NULL DEFAULT '',
  module text NOT NULL DEFAULT '',
  summary text NOT NULL DEFAULT '',
  highlights jsonb NOT NULL DEFAULT '[]'::jsonb,
  labels jsonb NOT NULL DEFAULT '[]'::jsonb,
  files_changed integer NOT NULL DEFAULT 0,
  additions integer NOT NULL DEFAULT 0,
  deletions integer NOT NULL DEFAULT 0,
  html_url text NOT NULL DEFAULT '',
  merged_at timestamptz,
  closed_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (repository, number)
);

CREATE INDEX IF NOT EXISTS pull_requests_created_idx ON pull_requests (created_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS pull_requests_state_idx ON pull_requests (state, created_at DESC);
