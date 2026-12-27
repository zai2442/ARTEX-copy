ALTER TABLE llm_context ADD COLUMN parts_meta JSONB;

COMMENT ON COLUMN llm_context.parts_meta IS
    'Schema-versioned System prompt part metadata and SHA-256 fingerprints; prompt bodies are not stored. SHA-256 is vulnerable to offline guessing for low-entropy parts. cache_boundary describes the ARTEX System-segment prefix, not provider cache hits (which are reported by cache_read/cache_write usage).';
