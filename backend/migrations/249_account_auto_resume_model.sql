-- Null means the scheduler does not own this pause. Never infer ownership for old rows.
ALTER TABLE accounts ADD COLUMN IF NOT EXISTS auto_resume_model TEXT;
