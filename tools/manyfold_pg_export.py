#!/usr/bin/env python3
"""Copy the Manyfold tables that `modelfold import-manyfold` reads from Postgres into a SQLite file.

Usage: manyfold_pg_export.py OUT.sqlite3 PSQL_COMMAND...

Everything after OUT is the psql command to run, for example:
  manyfold_pg_export.py out.sqlite3 psql postgresql://user@host/manyfold
  manyfold_pg_export.py out.sqlite3 docker exec manyfold-db psql -U manyfold -d manyfold

Only reads from Postgres. Needs Python 3 and no extra packages.
"""
import csv
import io
import os
import sqlite3
import subprocess
import sys

TABLES = {
    "libraries": "id,name,path",
    "tags": "id,name",
    "taggings": "id,tag_id,taggable_type,taggable_id",
    "links": "id,url,linkable_type,linkable_id",
    "model_files": "id,public_id,model_id,filename,size,y_up::int AS y_up,created_at",
    "models": "id,public_id,library_id,name,path,preview_file_id,notes,caption,license,created_at,updated_at",
}
INTS = {"id", "tag_id", "taggable_id", "linkable_id", "model_id", "size", "y_up", "library_id", "preview_file_id"}


def main():
    if len(sys.argv) < 3:
        sys.exit(__doc__)
    out, psql = sys.argv[1], sys.argv[2:]
    if os.path.exists(out):
        sys.exit(f"{out} already exists")

    tables = {}
    for table, cols in TABLES.items():
        copy = f"COPY (SELECT {cols} FROM {table}) TO STDOUT WITH CSV HEADER"
        res = subprocess.run(psql + ["-v", "ON_ERROR_STOP=1", "-c", copy], stdout=subprocess.PIPE, encoding="utf-8")
        if res.returncode:
            sys.exit(f"reading {table} failed")
        tables[table] = list(csv.reader(io.StringIO(res.stdout, newline="")))

    db = sqlite3.connect(out)
    for table, (head, *rows) in tables.items():
        decl = ",".join(f"{c} {'INTEGER' if c in INTS else 'TEXT'}" for c in head)
        db.execute(f"CREATE TABLE {table} ({decl})")
        marks = ",".join("?" * len(head))
        db.executemany(f"INSERT INTO {table} VALUES ({marks})", [[v or None for v in r] for r in rows])
        print(f"{table}: {len(rows)}")
    db.commit()
    db.close()


if __name__ == "__main__":
    main()
