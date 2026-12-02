-- How long the pre-signed S3 link in a call.recording_ready webhook stays
-- valid. 1 minute .. 7 days (S3's SigV4 maximum).
ALTER TABLE tenants
    ADD COLUMN s3_link_ttl_seconds INTEGER NOT NULL DEFAULT 3600
        CHECK (s3_link_ttl_seconds BETWEEN 60 AND 604800);
