CREATE TABLE chat_sessions (
  id uuid PRIMARY KEY,
  principal_id uuid NOT NULL REFERENCES principals(id) ON DELETE CASCADE,
  title text NOT NULL,
  updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  UNIQUE (id, principal_id)
);
CREATE INDEX chat_sessions_recent ON chat_sessions(principal_id, updated_at DESC, id DESC);

ALTER TABLE case_chat_turns ALTER COLUMN case_id DROP NOT NULL,
  ADD COLUMN chat_id uuid,
  ADD CHECK (num_nonnulls(case_id, chat_id) = 1),
  ADD FOREIGN KEY (chat_id, principal_id) REFERENCES chat_sessions(id, principal_id) ON DELETE CASCADE;
CREATE UNIQUE INDEX chat_session_pending ON case_chat_turns(chat_id)
  WHERE chat_id IS NOT NULL AND answer='' AND error='';
CREATE INDEX chat_session_history ON case_chat_turns(chat_id, created_at DESC) WHERE chat_id IS NOT NULL;
CREATE INDEX chat_cases_by_owner ON case_chat_turns(principal_id, case_id, created_at DESC) WHERE case_id IS NOT NULL;
