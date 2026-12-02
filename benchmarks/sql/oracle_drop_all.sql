-- Empties the benchmark destination: every table of the benchmark user
-- (target, staging leftovers, other tools' tables) and Airbyte's internal schema.
SET FEEDBACK OFF
BEGIN
  FOR t IN (SELECT OWNER, TABLE_NAME FROM ALL_TABLES WHERE OWNER IN (USER, 'AIRBYTE_INTERNAL')) LOOP
    EXECUTE IMMEDIATE 'DROP TABLE "' || t.OWNER || '"."' || t.TABLE_NAME || '" CASCADE CONSTRAINTS PURGE';
  END LOOP;
END;
/
EXIT
