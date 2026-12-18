-- Do not leave rotated credentials usable without their replay history.
UPDATE mcp_oauth_grants SET revoked_at = UNIX_TIMESTAMP()
WHERE revoked_at IS NULL AND EXISTS (
    SELECT 1 FROM mcp_oauth_refresh_tokens r
    WHERE r.grant_id = mcp_oauth_grants.id AND r.digest <> mcp_oauth_grants.refresh_digest
);
DROP TABLE IF EXISTS mcp_oauth_refresh_tokens;
