-- docs/adr/0091 step 11c: the kubectl shim cluster_access granted is gone and core no longer reads the column.
ALTER TABLE repos DROP COLUMN cluster_access;
