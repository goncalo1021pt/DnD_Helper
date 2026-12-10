-- An open codex (#446): a hero's homebrew is admitted at the table the moment
-- it is carried in, rather than held at the door for the DM. On by default —
-- for the tables that already exist too — because a casual table met the
-- strict one as a dead end; a DM who wants every entry read first turns it off.
ALTER TABLE campaigns ADD COLUMN open_codex BOOLEAN NOT NULL DEFAULT true;
