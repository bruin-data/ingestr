-- Runs as SYSDBA at container initialization (docker-compose mounts it into
-- /container-entrypoint-initdb.d).
--
-- gvenzl/oracle-free ships two 10MB redo groups, so bulk loads spend most of
-- their time in "log file switch (checkpoint incomplete)". Production systems
-- (and Exadata) use GB-sized logs.
ALTER DATABASE ADD LOGFILE GROUP 11 ('/opt/oracle/oradata/FREE/redo11.log') SIZE 1G;
ALTER DATABASE ADD LOGFILE GROUP 12 ('/opt/oracle/oradata/FREE/redo12.log') SIZE 1G;
ALTER DATABASE ADD LOGFILE GROUP 13 ('/opt/oracle/oradata/FREE/redo13.log') SIZE 1G;
ALTER SYSTEM SWITCH LOGFILE;
ALTER SYSTEM SWITCH LOGFILE;
ALTER SYSTEM SWITCH LOGFILE;
ALTER SYSTEM CHECKPOINT;
BEGIN
  FOR g IN (SELECT GROUP# FROM V$LOG WHERE GROUP# < 11) LOOP
    EXECUTE IMMEDIATE 'ALTER DATABASE DROP LOGFILE GROUP ' || g.GROUP#;
  END LOOP;
END;
/
-- The automatic stats/advisor jobs otherwise wake up in the maintenance
-- window and compete with the load on Oracle Free's 2-thread CPU cap.
BEGIN DBMS_AUTO_TASK_ADMIN.DISABLE; END;
/
BEGIN
  FOR w IN (SELECT WINDOW_NAME FROM DBA_SCHEDULER_WINDOWS WHERE ACTIVE='TRUE') LOOP
    DBMS_SCHEDULER.CLOSE_WINDOW(w.WINDOW_NAME);
  END LOOP;
END;
/
SELECT GROUP#, BYTES/1024/1024 MB, STATUS FROM V$LOG;
EXIT
