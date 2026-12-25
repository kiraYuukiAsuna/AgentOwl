-- Non-null only until a native event takes ownership of this archive row.
ALTER TABLE source_messages ADD COLUMN cli_metadata jsonb;
