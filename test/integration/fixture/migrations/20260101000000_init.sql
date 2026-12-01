-- Statement 1
SET statement_timeout = 30000;
SET lock_timeout = 3000;
CREATE TABLE contact (
    id bigint PRIMARY KEY,
    email text NOT NULL
);

