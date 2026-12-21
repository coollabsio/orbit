-- SQLite
-- A separate profile for one workspace (#49). While a member has a row here, the people of that workspace see its
-- title, pronouns, bio and phone number in place of the account's. An empty part stays empty: it does not fall back
-- to the account. The display name, the picture and the time zone stay the same in every workspace. The row goes with
-- the membership.
CREATE TABLE member_profiles (
    workspace_id TEXT NOT NULL,
    user_id TEXT NOT NULL,
    title TEXT CHECK (title IS NULL OR length(title) BETWEEN 1 AND 80),
    pronouns TEXT CHECK (pronouns IS NULL OR length(pronouns) BETWEEN 1 AND 40),
    bio TEXT CHECK (bio IS NULL OR length(bio) BETWEEN 1 AND 500),
    phone TEXT CHECK (phone IS NULL OR length(phone) BETWEEN 1 AND 32),
    updated_at INTEGER NOT NULL,
    PRIMARY KEY (workspace_id, user_id),
    FOREIGN KEY (workspace_id, user_id) REFERENCES memberships(workspace_id, user_id) ON DELETE CASCADE
) WITHOUT ROWID;
