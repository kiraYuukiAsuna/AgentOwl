CREATE VIEW argos_sources AS
WITH connectors AS (
  SELECT id,name,data FROM configs WHERE kind='connectors'
    AND COALESCE(data->>'enabled','true')='true' AND COALESCE(data->>'status','') NOT IN ('disabled','revoked')
), gh AS (
  SELECT ch.id,co.data->>'base_url' AS base_url,
    CASE WHEN NULLIF(co.data->>'repository_id','') IS NOT NULL OR NULLIF(co.data->>'owner','') IS NULL OR NULLIF(co.data->>'repo','') IS NULL
      THEN repo.data->>'owner'||'/'||(repo.data->>'repo') ELSE co.data->>'owner'||'/'||(co.data->>'repo') END AS full_name,
    ch.data->>'external_id' AS external_id
  FROM configs ch JOIN connectors co ON co.id::text=ch.data->>'connector_id' AND co.data->>'provider'='github'
  LEFT JOIN configs repo ON repo.kind='repositories' AND repo.id::text=COALESCE(NULLIF(co.data->>'repository_id',''),ch.data->>'repository_id')
  WHERE ch.kind='channels' AND ch.data->>'enabled'='true'
    AND (COALESCE(NULLIF(co.data->>'repository_id',''),NULLIF(ch.data->>'repository_id','')) IS NULL OR repo.data->>'enabled'='true')
), repos AS (
  SELECT id,base_url,full_name FROM gh WHERE lower(external_id)=lower(full_name) OR external_id ~ '^(issue|pull):[1-9][0-9]*$'
  UNION ALL SELECT id,data->'config'->>'base_url', (data->>'owner')||'/'||(data->>'repo') FROM configs
  WHERE kind='repositories' AND data->>'enabled'='true'
)
SELECT ch.id::text AS lookup_id,jsonb_build_array('group',co.id,co.data->>'provider',co.data->>'base_url',co.data->>'app_id',co.data->>'tenant_id',ch.data->>'external_id',ch.data->>'visibility')::text AS scope,
  '群 · '||ch.name||' · '||(ch.data->>'external_id') AS label
FROM configs ch JOIN connectors co ON co.id::text=ch.data->>'connector_id'
WHERE ch.kind='channels' AND (ch.data->>'enabled'='true' OR COALESCE(ch.data->>'lark_sync_identity',
  CASE WHEN ch.data->>'lark_cli_enabled'='true' THEN 'user' END) IN ('user','bot'))
  AND NULLIF(ch.data->>'external_id','') IS NOT NULL AND co.data->>'provider' IN ('feishu','lark')
UNION ALL
SELECT DISTINCT th.channel_key,jsonb_build_array('private',th.channel_key,co.data->>'provider',co.data->>'base_url',co.data->>'app_id',co.data->>'tenant_id')::text,
  '私聊 · '||co.name||' · '||split_part(th.channel_key,':',3)
FROM source_threads th JOIN connectors co ON co.id=th.connector_id
WHERE th.channel_key LIKE 'private:%' AND co.data->>'provider' IN ('feishu','lark')
UNION ALL
SELECT id::text,jsonb_build_array('github',rtrim(COALESCE(NULLIF(base_url,''),'https://api.github.com'),'/'),lower(full_name))::text,
  'GitHub · '||full_name FROM repos WHERE full_name IS NOT NULL AND full_name LIKE '%_/_%';

CREATE TABLE argos_diagnostics (
  scope text NOT NULL,
  settings_version bigint NOT NULL,
  log_id text NOT NULL,
  summary text NOT NULL,
  usable boolean NOT NULL,
  expires_at timestamptz NOT NULL,
  PRIMARY KEY(scope,settings_version,log_id)
);
CREATE INDEX argos_diagnostics_expiry ON argos_diagnostics(expires_at);
ALTER TABLE replies ADD COLUMN argos_ref jsonb;
