#!/usr/bin/env python3
# shiftsql.py sqlite DB DAYS: print the SQL that moves every *_at column back by DAYS days
import sqlite3,sys
db=sqlite3.connect(sys.argv[1]); days=int(sys.argv[2]); ms=days*86400000
skip={'schedules','jobs','job_attempts','schema_migrations','job_limits','installation_state'}
for (t,) in db.execute("select name from sqlite_master where type='table' and name not like 'sqlite_%' order by 1"):
    if t in skip or t.endswith('_search') or t.endswith('_search_data') or t.endswith('_fts') or '_fts_' in t: continue
    cols=[r[1] for r in db.execute(f'pragma table_info("{t}")') if r[1].endswith('_at') and r[2].upper() in ('INTEGER','BIGINT')]
    if cols: print(f'UPDATE "{t}" SET '+', '.join(f'"{c}" = "{c}" - {ms} ' for c in cols).replace(' ,',',')+';')
