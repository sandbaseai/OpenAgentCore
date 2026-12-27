-- +goose Up
ALTER TABLE session_artifacts DROP CONSTRAINT session_artifacts_size_bytes_check;
ALTER TABLE session_artifacts ADD CONSTRAINT session_artifacts_size_bytes_check CHECK (((size_bytes >= 0) AND (size_bytes <= 524288000)));
