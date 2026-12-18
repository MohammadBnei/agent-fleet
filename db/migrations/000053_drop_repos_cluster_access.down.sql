-- Data is not restored: every repo comes back with cluster_access false.
ALTER TABLE repos ADD COLUMN cluster_access BOOLEAN NOT NULL DEFAULT false;
