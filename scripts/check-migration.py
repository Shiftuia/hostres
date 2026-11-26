#!/usr/bin/env python3
"""Temporary design-time check of a goose migration (replaced by a Go test in Ф2, ADR-0001 §15).

Applies the Up section to an empty in-memory SQLite DB, runs statements that the CHECK constraints must accept
or reject, applies Down, lists every TEXT column with whether an enum CHECK constrains it, and compares each
enum CHECK with the matching enum in contracts/v1/common.schema.json. No regular expressions: text is scanned
with plain string operations.

Usage: python3 -I scripts/check-migration.py db/migrations/0001_init.sql
This is not an acceptance test; acceptance tests live in acceptance/ and are written separately.
"""
import json
import pathlib
import sqlite3
import sys

mig = pathlib.Path(sys.argv[1]).resolve()
text = mig.read_text()
up = text.split("-- +goose Up", 1)[1].split("-- +goose Down", 1)[0]
down = text.split("-- +goose Down", 1)[1]
db = sqlite3.connect(":memory:", isolation_level=None)
db.execute("PRAGMA foreign_keys=ON")
db.executescript(up)
n = db.execute("select count(*) from sqlite_master where type in ('table','view','index','trigger')").fetchone()[0]
print("sqlite", sqlite3.sqlite_version, "- up ok:", n, "objects")
fails = 0
H = "x'" + "00112233445566778899aabbccddeeff" * 2 + "'"
S = "'0193a6f0-1c2d-7a3b-8c4d-5e6f7a8b9c0d'"
S2 = "'0193a5d0-0001-7000-8000-00000000fa20'"
LID = lambda k: f"'0193a6f0-2a00-7b11-9c22-0d33e44f{k:04x}'"
L = "insert into leases(id,host_id,session_id,tenant,request_id,request_sha256,profile_key,class,cpu_tokens,mem_mib,gpu"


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


good("daemon start", "insert into daemon_starts(host_id,boot_id,manager_pid,manager_start_ticks,mode,reset_cause,contract_minor,contract_patch,started_at_ms) values('homeserver','6f1c2a3b-4d5e-4f60-8a9b-0c1d2e3f4a5b',1234,99,'cgroup','none',0,0,1)")
good("session (unbound)", f"insert into sessions(id,secret_sha256,tenant,holder,ttl_s,bind_peer,state,opened_epoch,opened_at_ms,last_heartbeat_at_ms,expires_at_ms) values({S},{H},'variants','engine',60,0,'active',1,1,1,61)")
good("session (peer-bound)", f"insert into sessions(id,secret_sha256,tenant,holder,ttl_s,bind_peer,peer_pid,peer_start_ticks,state,opened_epoch,opened_at_ms,last_heartbeat_at_ms,expires_at_ms) values({S2},{H},'adhoc','run',30,1,4242,777,'active',1,1,1,31)")
good("queued interactive lease", f"{L},state,enqueued_at_ms,eligible_since_ms) values({LID(1)},'homeserver',{S},'variants','r1',{H},'variants:render','interactive',6,6144,'exclusive','queued',1,1)")
good("granted lease", f"{L},state,enqueued_at_ms,granted_at_ms,mode,cpu_weight,mem_high_mib,mem_max_mib) values({LID(2)},'homeserver',{S},'variants','r2',{H},'p','prod',4,12288,'exclusive','granted',1,2,'cgroup',400,12288,18432)")
good("slots grant", f"{L},state,enqueued_at_ms,granted_at_ms,mode) values({LID(3)},'homeserver',{S},'variants','r9',{H},'p','work',2,0,'none','granted',1,2,'slots')")
good("same request_id, other session", f"{L},state,enqueued_at_ms) values({LID(4)},'homeserver',{S2},'adhoc','r1',{H},'adhoc:x','work',1,0,'none','queued',1)")
good("GPU-only lease", f"{L},state,enqueued_at_ms) values({LID(5)},'homeserver',{S},'variants','r5',{H},'p','prod',0,0,'exclusive','queued',1)")
good("confirm after grant", f"update leases set confirmed_at_ms=3 where id={LID(2)}")
good("rejected interactive from faro", f"{L},state,end_reason,enqueued_at_ms,ended_at_ms) values({LID(6)},'homeserver',{S2},'faro','r6',{H},'p','interactive',1,0,'none','rejected','class_not_allowed',1,1)")
good("lease_waits row", f"insert into lease_waits(lease_id,reason,wait_ms) values({LID(2)},'gpu_held',60000)")
good("switch", "insert into switches(key,value,actor,reason_code,at_ms) values('pause_work',1,'dima','maintenance',1)")
good("wait_alert_s switch", "insert into switches(key,value,actor,reason_code,at_ms) values('wait_alert_s',14400,'dima','test',1)")
good("event", f"insert into events(id,at_ms,epoch,kind,severity,lease_id,session_id,contract_minor,payload_json) values('0193a6f3-aaaa-7bbb-8ccc-dddddddd1203',1,1,'lease_granted','info',{LID(2)},{S},0,'{{\"to_state\":\"granted\"}}')")
good("confirm denied event", f"insert into events(id,at_ms,epoch,kind,severity,lease_id,session_id,contract_minor,payload_json) values('0193a6f3-aaaa-7bbb-8ccc-dddddddd1205',1,1,'lease_confirm_denied','warning',{LID(2)},{S},0,'{{}}')")
good("alert event", "insert into events(id,at_ms,epoch,kind,severity,contract_minor,payload_json) values('0193a6f3-aaaa-7bbb-8ccc-dddddddd1204',1,1,'enforcement_error','alert',0,'{}')")
good("granted -> draining (pending reason)", f"update leases set state='draining', end_reason='session_expired', outcome=NULL where id={LID(2)}")
good("draining zombie marker", f"update leases set zombie_alerted_at_ms=400000 where id={LID(2)}")
good("draining -> expired", f"update leases set state='expired', ended_at_ms=9 where id={LID(2)}")
good("receipt", f"insert into usage_receipts(lease_id,sampled,samples,waited_ms,held_ms,cpu_usec,mem_peak_bytes,mem_high_events,mem_max_events,mem_oom_kills,finalized_at_ms) values({LID(2)},1,3,1,7,100,5,0,0,0,9)")
good("usage sample", f"insert into usage(lease_id,sampled_at_ms,cpu_usage_usec,mem_current_bytes,mem_peak_bytes,mem_events_high,mem_events_max,mem_events_oom_kill) values({LID(1)},10,5,5,5,0,0,0)")
good("current switches view", "select * from switches_current")

bad("unknown class", f"{L},state,enqueued_at_ms) values({LID(20)},'h',{S},'variants','r20',{H},'p','urgent',1,0,'none','queued',1)")
bad("unknown tenant", f"{L},state,enqueued_at_ms) values({LID(21)},'h',{S},'shuffler','r21',{H},'p','work',1,0,'none','queued',1)")
bad("interactive from faro, queued", f"{L},state,enqueued_at_ms) values({LID(22)},'h',{S2},'faro','r22',{H},'p','interactive',1,0,'none','queued',1)")
bad("no resources", f"{L},state,enqueued_at_ms) values({LID(23)},'h',{S},'variants','r23',{H},'p','work',0,0,'none','queued',1)")
bad("missing profile_key", f"insert into leases(id,host_id,session_id,tenant,request_id,request_sha256,class,cpu_tokens,mem_mib,gpu,state,enqueued_at_ms) values({LID(24)},'h',{S},'variants','r24',{H},'work',1,0,'none','queued',1)")
bad("duplicate request id in session", f"{L},state,enqueued_at_ms) values({LID(25)},'h',{S},'variants','r1',{H},'p','work',1,0,'none','queued',1)")
bad("id with dashes removed", f"{L},state,enqueued_at_ms) values('0193a6f02a007b119c220d33e44f0099','h',{S},'variants','r26',{H},'p','work',1,0,'none','queued',1)")
bad("uppercase id", f"{L},state,enqueued_at_ms) values(upper({LID(27)}),'h',{S},'variants','r27',{H},'p','work',1,0,'none','queued',1)")
bad("removed column parent_lease_id", f"{L},state,enqueued_at_ms,parent_lease_id) values({LID(28)},'h',{S},'variants','r28',{H},'p','work',0,0,'exclusive','queued',1,{LID(3)})")
bad("confirm on queued lease", f"update leases set confirmed_at_ms=5 where id={LID(1)}")
bad("confirm before grant", f"update leases set confirmed_at_ms=1 where id={LID(3)}")
bad("removed end_reason parent_ended", f"update leases set state='released', end_reason='parent_ended', ended_at_ms=5 where id={LID(3)}")
bad("granted without grant columns", f"update leases set state='granted', eligible_since_ms=NULL where id={LID(1)}")
bad("expired with client_release", f"update leases set state='expired', end_reason='client_release', ended_at_ms=5 where id={LID(3)}")
bad("draining with final-only reason", f"update leases set state='draining', end_reason='wait_timeout' where id={LID(3)}")
bad("draining without reason", f"update leases set state='draining' where id={LID(3)}")
bad("terminal without end_reason", f"update leases set state='cancelled', ended_at_ms=5, eligible_since_ms=NULL where id={LID(1)}")
bad("cancelled with granted_at", f"update leases set state='cancelled', end_reason='client_cancel', ended_at_ms=5 where id={LID(3)}")
bad("queued with end_reason", f"update leases set end_reason='client_cancel' where id={LID(1)}")
bad("old outcome yielded", f"update leases set outcome='yielded' where id={LID(3)}")
bad("slots grant with weight", f"update leases set cpu_weight=200 where id={LID(3)}")
bad("mem_high without mem_max", f"update leases set mem_max_mib=NULL where id={LID(2)}")
bad("zombie marker on granted", f"update leases set zombie_alerted_at_ms=1 where id={LID(3)}")
bad("lease_waits unknown reason", f"insert into lease_waits(lease_id,reason,wait_ms) values({LID(1)},'borrow_cap',5)")
bad("lease_waits zero", f"insert into lease_waits(lease_id,reason,wait_ms) values({LID(1)},'cpu_capacity',0)")
bad("pause value 2", "insert into switches(key,value,actor,reason_code,at_ms) values('pause_bg',2,'dima','maintenance',1)")
bad("removed switch key", "insert into switches(key,value,actor,reason_code,at_ms) values('cpu_overcommit_pct',150,'dima','test',1)")
bad("capacity 0", "insert into switches(key,value,actor,reason_code,at_ms) values('cpu_capacity_tokens',0,'dima','test',1)")
bad("wait_alert_s too small", "insert into switches(key,value,actor,reason_code,at_ms) values('wait_alert_s',10,'dima','test',1)")
bad("unknown actor", "insert into switches(key,value,actor,reason_code,at_ms) values('pause_bg',1,'someone','maintenance',1)")
bad("event update", "update events set kind='lease_released' where seq=1")
bad("event bad kind", "insert into events(id,at_ms,epoch,kind,severity,contract_minor,payload_json) values('0193a6f3-aaaa-7bbb-8ccc-dddddddd1301',1,1,'loan_opened','info',0,'{}')")
bad("lease event without session", f"insert into events(id,at_ms,epoch,kind,severity,lease_id,contract_minor,payload_json) values('0193a6f3-aaaa-7bbb-8ccc-dddddddd1302',1,1,'hold_overdue','warning',{LID(2)},0,'{{}}')")
bad("confirm denied as info", f"insert into events(id,at_ms,epoch,kind,severity,lease_id,session_id,contract_minor,payload_json) values('0193a6f3-aaaa-7bbb-8ccc-dddddddd1305',1,1,'lease_confirm_denied','info',{LID(2)},{S},0,'{{}}')")
bad("event wrong severity", "insert into events(id,at_ms,epoch,kind,severity,contract_minor,payload_json) values('0193a6f3-aaaa-7bbb-8ccc-dddddddd1303',1,1,'enforcement_error','info',0,'{}')")
bad("event payload not object", "insert into events(id,at_ms,epoch,kind,severity,contract_minor,payload_json) values('0193a6f3-aaaa-7bbb-8ccc-dddddddd1304',1,1,'paused','info',0,'[1]')")
bad("session closed by ttl", f"update sessions set state='closed', end_reason='ttl_elapsed', ended_at_ms=5 where id={S}")
bad("peer_exited on unbound session", f"update sessions set state='expired', end_reason='peer_exited', ended_at_ms=5 where id={S}")
bad("bound session without peer", f"update sessions set peer_pid=NULL, peer_start_ticks=NULL where id={S2}")
bad("session active with end", f"update sessions set ended_at_ms=5 where id={S}")
bad("slots start with manager", "insert into daemon_starts(host_id,boot_id,manager_pid,manager_start_ticks,mode,reset_cause,contract_minor,contract_patch,started_at_ms) values('h','6f1c2a3b-4d5e-4f60-8a9b-0c1d2e3f4a5b',1,1,'slots','none',0,0,1)")
bad("receipt unsampled with cpu", f"insert into usage_receipts(lease_id,sampled,samples,waited_ms,held_ms,cpu_usec,finalized_at_ms) values({LID(3)},0,0,1,1,100,9)")
bad("receipt sampled without mem events", f"insert into usage_receipts(lease_id,sampled,samples,waited_ms,held_ms,cpu_usec,mem_peak_bytes,finalized_at_ms) values({LID(3)},1,1,1,1,100,5,9)")
bad("usage FK", "insert into usage(lease_id,sampled_at_ms,cpu_usage_usec,mem_current_bytes,mem_peak_bytes,mem_events_high,mem_events_max,mem_events_oom_kill) values('0193a6f0-2a00-7b11-9c22-0d33e44fffff',10,5,5,5,0,0,0)")

db.executescript(down)
left = db.execute("select count(*) from sqlite_master where name not like 'sqlite_%'").fetchone()[0]
print("down ok:", left, "objects left")


def flat(sql):
    return " ".join(sql.split())


def in_list(sql, column):
    """Values of the first `<column> IN (...)` in sql, or None. Plain string scanning."""
    key = f"{column} IN ("
    start = sql.find(key)
    while start > 0 and (sql[start - 1].isalnum() or sql[start - 1] == "_"):
        start = sql.find(key, start + 1)
    if start < 0:
        return None
    body = sql[start + len(key): sql.index(")", start)]
    return [part.strip().strip("'") for part in body.split(",")]


# Every TEXT column, and whether an enum CHECK constrains it.
db2 = sqlite3.connect(":memory:")
db2.executescript(up)
tables = {}
for (table,) in db2.execute("select name from sqlite_master where type='table' and name not like 'sqlite_%'"):
    sql = flat(db2.execute("select sql from sqlite_master where name=?", (table,)).fetchone()[0])
    tables[table] = sql
    for col in db2.execute(f"pragma table_info({table})"):
        if col[2] == "TEXT":
            print(f"  text column {table}.{col[1]}: {'enum CHECK' if in_list(sql, col[1]) else 'non-enum (id/label/opaque key/evidence)'}")

# Enum CHECKs must equal the contract enums.
common = json.loads((mig.parents[2] / "contracts" / "v1" / "common.schema.json").read_text())["$defs"]
event_kinds = json.loads((mig.parents[2] / "contracts" / "v1" / "event.schema.json").read_text())["$defs"]["kind"]["enum"]
pairs = [("sessions", "tenant", common["tenant"]["enum"]), ("sessions", "state", common["session_state"]["enum"]),
         ("sessions", "end_reason", common["session_end_reason"]["enum"]), ("leases", "tenant", common["tenant"]["enum"]),
         ("leases", "class", common["class"]["enum"]), ("leases", "gpu", common["gpu"]["enum"]),
         ("leases", "state", common["lease_state"]["enum"]), ("leases", "end_reason", common["end_reason"]["enum"]),
         ("leases", "outcome", common["outcome"]["enum"]), ("leases", "mode", common["mode"]["enum"]),
         ("daemon_starts", "mode", common["mode"]["enum"]), ("lease_waits", "reason", common["wait_reason"]["enum"]),
         ("events", "kind", event_kinds), ("events", "severity", common["severity"]["enum"]),
         ("switches", "key", common["switch_key"]["enum"]), ("switches", "actor", common["actor"]["enum"]),
         ("switches", "reason_code", common["reason_code"]["enum"])]
for table, col, enum in pairs:
    got = in_list(tables[table], col)
    same = got is not None and sorted(got) == sorted(enum)
    if not same:
        fails += 1
    print(("ok  " if same else "FAIL"), f"enum {table}.{col} = contract ({len(enum)} values)")
sys.exit(1 if fails or left else 0)
