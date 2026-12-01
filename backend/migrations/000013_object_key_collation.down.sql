-- Inherit the table default used by migration 000001. The existing unique index
-- makes this atomic ALTER fail if any keys would become equal.
ALTER TABLE objects
    MODIFY object_key VARCHAR(512) NOT NULL;
