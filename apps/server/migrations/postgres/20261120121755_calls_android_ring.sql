-- Android phones whose app build rings for calls (the system call screen, through Core-Telecom). Older builds get
-- alert pushes only: a call push would show them nothing.
ALTER TABLE fcm_devices ADD COLUMN rings BIGINT NOT NULL DEFAULT 0 CHECK (rings IN (0, 1));
