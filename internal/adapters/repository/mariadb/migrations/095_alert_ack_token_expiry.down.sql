-- Revert explicit acknowledgement-capability expiry.
ALTER TABLE alerts DROP COLUMN IF EXISTS ack_token_expires_at;
