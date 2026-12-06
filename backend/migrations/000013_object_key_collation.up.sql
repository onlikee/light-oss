-- NO PAD binary ordering preserves case, accents and trailing spaces in object keys.
ALTER TABLE objects
    MODIFY object_key VARCHAR(512) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NOT NULL;
