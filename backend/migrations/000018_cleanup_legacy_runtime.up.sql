-- Drop retired runtime_machines table, obsolete admission settings row, and redundant receipt_key column.
DROP TABLE IF EXISTS runtime_machines;
DELETE FROM system_settings WHERE name = 'admission';
ALTER TABLE run_input_receipts DROP COLUMN IF EXISTS receipt_key;
