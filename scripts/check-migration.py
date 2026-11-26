#!/usr/bin/env python3
"""Design-time check of a goose migration: apply its Up section to an in-memory SQLite DB,
run statements that the CHECK constraints must accept or reject, apply Down, and list every
TEXT column with whether an enum CHECK constrains it.

Usage: python3 -I scripts/check-migration.py db/migrations/0001_init.sql
This is not an acceptance test; acceptance tests live in acceptance/ and are written separately.
"""
import re
import sqlite3
import sys

text = open(sys.argv[1]).read()
up = text.split("-- +goose Up", 1)[1].split("-- +goose Down", 1)[0]
down = text.split("-- +goose Down", 1)[1]
db = sqlite3.connect(":memory:", isolation_level=None)
db.execute("PRAGMA foreign_keys=ON")
db.executescript(up)
n = db.execute("select count(*) from sqlite_master where type in ('table','view','index','trigger')").fetchone()[0]
print("sqlite", sqlite3.sqlite_version, "- up ok:", n, "objects")
fails = 0
H = "x'" + "00112233445566778899aabbccddeeff" * 2 + "'"
S = "'0f1e2d3c4b5a69788796a5b4c3d2e1f0'"
L = "insert into leases(host_id,session_id,tenant,request_id,request_sha256,class,cpu_tokens,mem_mb,gpu,yield_mode"


def run(kind, name, sql):
    global fails
    try:
        db.execute(sql)
        ok, err = kind == "good", ""
    except sqlite3.Error as exc:
        ok, err = kind == "bad", str(exc)
    if not ok:
        fails += 1
    print(("ok  " if ok else "FAIL"), kind, name, ("" if ok or not err else ": " + err))


def good(name, sql):
    run("good", name, sql)


def bad(name, sql):
    run("bad", name, sql)


good("daemon start", "insert into daemon_starts(host_id,boot_id,mode,contract_version,started_at_ms) values('homeserver','6f1c2a3b-4d5e-4f60-8a9b-0c1d2e3f4a5b','cgroup','1.0.0',1)")
good("session", f"insert into sessions(id,secret_sha256,tenant,holder,ttl_s,state,opened_epoch,opened_at_ms,expires_at_ms) values({S},{H},'variants','engine',60,'active',1,1,61)")
good("queued lease", f"{L},state,enqueued_at_ms,aging_since_ms) values('homeserver',{S},'variants','r1',{H},'interactive',6,6144,'exclusive','none','queued',1,1)")
good("granted lease", f"{L},yield_within_s,state,enqueued_at_ms,granted_at_ms,mode,slice,cpu_weight,mem_high_mb,mem_max_mb) values('homeserver',{S},'variants','r2',{H},'prod',4,12288,'exclusive','chunk_end',180,'granted',1,2,'cgroup','res-prod-L2.slice',400,12288,18432)")
good("slots grant", f"{L},state,enqueued_at_ms,granted_at_ms,mode) values('homeserver',{S},'variants','r9',{H},'work',2,0,'none','none','granted',1,2,'slots')")
good("loan", "insert into loans(borrower_lease_id,lender_lease_id,resource,amount,opened_at_ms) values(1,2,'cpu',2,5)")
good("yield", "insert into yields(holder_lease_id,waiter_lease_id,mode,state,requested_at_ms,deadline_at_ms) values(2,1,'chunk_end','requested',1,201)")
good("switch", "insert into switches(key,value,actor,reason_code,at_ms) values('pause_work',1,'dima','maintenance',1)")
good("event", f"insert into events(at_ms,epoch,kind,lease_id,session_id,contract_version,payload_json) values(1,1,'lease_granted',1,{S},'1.0.0','{{\"to_state\":\"granted\"}}')")
good("granted -> draining", "update leases set state='draining', drain_cause='session_lost' where id=2")
good("draining -> expired", "update leases set state='expired', end_reason='session_expired', ended_at_ms=9 where id=2")
good("receipt", "insert into usage_receipts(lease_id,outcome,sampled,samples,waited_ms,held_ms,cpu_usec,finalized_at_ms) values(2,NULL,1,3,1,7,100,9)")
good("usage sample", "insert into usage(lease_id,sampled_at_ms,cpu_usage_usec,mem_current_bytes,mem_peak_bytes) values(1,10,5,5,5)")
good("current switches view", "select * from switches_current")

bad("unknown class", f"{L},state,enqueued_at_ms) values('h',{S},'variants','r3',{H},'urgent',1,0,'none','none','queued',1)")
bad("unknown tenant", f"{L},state,enqueued_at_ms) values('h',{S},'shuffler','r3',{H},'work',1,0,'none','none','queued',1)")
bad("no resources", f"{L},state,enqueued_at_ms) values('h',{S},'variants','r4',{H},'work',0,0,'none','none','queued',1)")
bad("yield without bound", f"{L},state,enqueued_at_ms) values('h',{S},'variants','r5',{H},'work',1,0,'exclusive','safe_point','queued',1)")
bad("duplicate request id", f"{L},state,enqueued_at_ms) values('h',{S},'variants','r1',{H},'work',1,0,'none','none','queued',1)")
bad("nested lease with cpu", f"{L},state,enqueued_at_ms,parent_lease_id) values('h',{S},'variants','r6',{H},'work',2,0,'exclusive','none','queued',1,3)")
bad("granted without grant columns", "update leases set state='granted' where id=1")
bad("expired with client_release", "update leases set state='expired', end_reason='client_release', ended_at_ms=5, granted_at_ms=2, mode='cgroup', slice='res-interactive-L1.slice', cpu_weight=600, aging_since_ms=NULL where id=1")
bad("terminal without end_reason", "update leases set state='cancelled', ended_at_ms=5, aging_since_ms=NULL where id=1")
bad("queued with end_reason", "update leases set end_reason='client_cancel' where id=1")
bad("draining without cause", "update leases set state='draining' where id=3")
bad("slots grant with slice", "update leases set slice='res-work-L3.slice', cpu_weight=200 where id=3")
bad("second open yield", "insert into yields(holder_lease_id,waiter_lease_id,mode,state,requested_at_ms,deadline_at_ms) values(2,1,'chunk_end','requested',2,202)")
bad("will_yield without eta", "update yields set state='will_yield', acked_at_ms=3 where id=1")
bad("closed loan without reason", "update loans set closed_at_ms=9 where id=1")
bad("loan to self", "insert into loans(borrower_lease_id,lender_lease_id,resource,amount,opened_at_ms) values(1,1,'cpu',1,5)")
bad("loan of gpu", "insert into loans(borrower_lease_id,lender_lease_id,resource,amount,opened_at_ms) values(1,3,'gpu',1,5)")
bad("pause value 2", "insert into switches(key,value,actor,reason_code,at_ms) values('pause_bg',2,'dima','maintenance',1)")
bad("overcommit 1000", "insert into switches(key,value,actor,reason_code,at_ms) values('cpu_overcommit_pct',1000,'dima','test',1)")
bad("unknown switch key", "insert into switches(key,value,actor,reason_code,at_ms) values('cpu_quota',1,'dima','maintenance',1)")
bad("unknown actor", "insert into switches(key,value,actor,reason_code,at_ms) values('pause_bg',1,'someone','maintenance',1)")
bad("event update", "update events set kind='lease_released' where id=1")
bad("event bad kind", "insert into events(at_ms,epoch,kind,contract_version,payload_json) values(1,1,'something','1.0.0','{}')")
bad("lease event without lease", "insert into events(at_ms,epoch,kind,contract_version,payload_json) values(1,1,'lease_granted','1.0.0','{}')")
bad("event payload not object", "insert into events(at_ms,epoch,kind,contract_version,payload_json) values(1,1,'paused','1.0.0','[1]')")
bad("session closed by ttl", "update sessions set state='closed', end_reason='ttl_elapsed', ended_at_ms=5")
bad("session active with end", "update sessions set ended_at_ms=5")
bad("receipt unsampled with cpu", "insert into usage_receipts(lease_id,sampled,samples,waited_ms,held_ms,cpu_usec,finalized_at_ms) values(3,0,0,1,1,100,9)")
bad("usage FK", "insert into usage(lease_id,sampled_at_ms,cpu_usage_usec,mem_current_bytes,mem_peak_bytes) values(99,10,5,5,5)")

db.executescript(down)
left = db.execute("select count(*) from sqlite_master where name not like 'sqlite_%'").fetchone()[0]
print("down ok:", left, "objects left")

# AC-4 audit: every TEXT column, and whether an enum CHECK constrains it.
db2 = sqlite3.connect(":memory:")
db2.executescript(up)
for (table,) in db2.execute("select name from sqlite_master where type='table' and name not like 'sqlite_%'"):
    sql = db2.execute("select sql from sqlite_master where name=?", (table,)).fetchone()[0]
    for col in db2.execute(f"pragma table_info({table})"):
        if col[2] == "TEXT":
            enum = re.search(rf"\b{col[1]}\s+IN\s*\(", sql) is not None
            print(f"  text column {table}.{col[1]}: {'enum CHECK' if enum else 'non-enum (label/id/evidence)'}")
sys.exit(1 if fails or left else 0)
