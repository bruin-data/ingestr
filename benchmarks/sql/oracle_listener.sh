#!/bin/bash
# Lets connectors that only take a SID (Airbyte destination-oracle) reach the
# FREEPDB1 service. Mounted into /container-entrypoint-initdb.d.
set -e
for f in "$ORACLE_BASE_HOME/network/admin/listener.ora" /opt/oracle/oradata/dbconfig/FREE/listener.ora; do
    [ -f "$f" ] || continue
    grep -q USE_SID_AS_SERVICE_LISTENER "$f" || echo "USE_SID_AS_SERVICE_LISTENER = ON" >> "$f"
done
lsnrctl reload >/dev/null
