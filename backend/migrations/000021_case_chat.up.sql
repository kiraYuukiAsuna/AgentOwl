CREATE TABLE case_chat_turns (
 id uuid PRIMARY KEY,
 case_id uuid NOT NULL REFERENCES cases(id) ON DELETE CASCADE,
 principal_id uuid NOT NULL REFERENCES principals(id) ON DELETE CASCADE,
 question text NOT NULL,
 answer text NOT NULL DEFAULT '',
 error text NOT NULL DEFAULT '',
 created_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX case_chat_history ON case_chat_turns(case_id, principal_id, created_at DESC);
CREATE UNIQUE INDEX case_chat_pending ON case_chat_turns(case_id, principal_id) WHERE answer='' AND error='';
