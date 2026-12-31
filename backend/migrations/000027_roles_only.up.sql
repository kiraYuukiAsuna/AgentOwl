-- Retire the single-value role column. Members keep every role in the roles array.
UPDATE principals SET roles = ARRAY[role] WHERE cardinality(roles) = 0 AND role <> '';
ALTER TABLE principals DROP COLUMN IF EXISTS role;
