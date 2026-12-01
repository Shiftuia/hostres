#!/usr/bin/env python3
"""Check the initial goose migration.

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
L = "insert into leases(id,session_id,tenant,request_id,request_sha256,class,cpu_tokens,mem_mib,gpu"
I1 = "'0193a5c0-0000-7000-8000-000000000001'"
I2 = "'0193a5c0-0000-7000-8000-000000000002'"
DS = "insert into daemon_starts(instance_id,host_id,boot_id,manager_pid,manager_start_ticks,mode,reset_cause,contract_minor,contract_patch,started_at_ms"
EV = "insert into events(id,at_ms,epoch,kind,severity,lease_id,session_id,contract_minor,payload_json)"
EVN = "insert into events(id,at_ms,epoch,kind,severity,contract_minor,payload_json)"
SW = "insert into switches(key,value,actor,reason_code,at_ms)"
RC = "insert into usage_receipts(lease_id,measured,held_ms,cpu_usec,mem_peak_bytes,mem_high_events,mem_max_events,mem_oom_kills,finalized_at_ms)"


def def_(k):
    return f"'0193a6f3-aaaa-7bbb-8ccc-dddddddd{k:04d}'"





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


good("daemon start", f"{DS}) values({I1},'homeserver','6f1c2a3b-4d5e-4f60-8a9b-0c1d2e3f4a5b',1234,99,'cgroup','none',0,0,1000)")
good("session (unbound)", f"insert into sessions(id,secret_sha256,tenant,holder,ttl_s,bind_peer,state,opened_epoch,opened_at_ms,last_heartbeat_at_ms,expires_at_ms) values({S},{H},'client-c','engine',60,0,'active',1,1,1,61)")
good("session (peer-bound)", f"insert into sessions(id,secret_sha256,tenant,holder,ttl_s,bind_peer,peer_pid,peer_start_ticks,state,opened_epoch,opened_at_ms,last_heartbeat_at_ms,expires_at_ms) values({S2},{H},'adhoc','run',30,1,4242,777,'active',1,1,1,31)")
good("queued interactive lease", f"{L},state,enqueued_at_ms,wait_mark_boot_ms) values({LID(1)},{S},'client-c','r1',{H},'interactive',6,6144,'exclusive','queued',1,7)")
good("granted lease", f"{L},state,enqueued_at_ms,granted_at_ms,mode,cpu_weight,mem_high_mib,mem_max_mib) values({LID(2)},{S},'client-c','r2',{H},'prod',4,12288,'exclusive','granted',1,2,'cgroup',400,12288,18432)")
good("slots grant", f"{L},state,enqueued_at_ms,granted_at_ms,mode) values({LID(3)},{S},'client-c','r9',{H},'work',2,0,'none','granted',1,2,'slots')")
good("same request_id, other session", f"{L},state,enqueued_at_ms,wait_mark_boot_ms) values({LID(4)},{S2},'adhoc','r1',{H},'work',1,0,'none','queued',1,7)")
good("GPU-only lease", f"{L},state,enqueued_at_ms,wait_mark_boot_ms) values({LID(5)},{S},'client-c','r5',{H},'prod',0,0,'exclusive','queued',1,7)")
good("confirm after grant", f"update leases set confirmed_at_ms=3 where id={LID(2)}")
# V-13: confirm needs the slice verified by an inspection of the current start; cgroup leases only.
good("slice verified in this start (V-13)", f"update leases set verified_epoch=1 where id={LID(2)}")
# V-12: queued leases carry a boot-clock mark; phase A folds the crash interval under daemon_recovering.
good("crash interval folded under daemon_recovering (V-12)", f"insert into lease_waits(lease_id,reason,wait_ms) values({LID(1)},'daemon_recovering',3000) on conflict(lease_id,reason) do update set wait_ms=wait_ms+excluded.wait_ms")
good("wait mark moves at a fold (V-12)", f"update leases set wait_mark_boot_ms=62000 where id={LID(1)}")
good("leaving the queue clears the wait mark (V-12)", f"update leases set state='granted', granted_at_ms=2, mode='slots', wait_mark_boot_ms=NULL where id={LID(4)}")
# A backward wall-clock step must never make a write fail; wall columns are records only.
good("confirm, wall clock stepped back past the grant", f"update leases set confirmed_at_ms=1 where id={LID(3)}")
good("granted, wall clock stepped back past the enqueue", f"{L},state,enqueued_at_ms,granted_at_ms,mode) values({LID(7)},{S},'client-c','r7',{H},'work',1,0,'none','granted',5000,10,'slots')")
good("wait_long marker after a backward step", f"update leases set wait_long_alerted_at_ms=9000 where id={LID(7)}")
good("reclaim done, wall clock stepped back past the start", "update daemon_starts set reclaim_done_at_ms=10 where epoch=1")
good("ended, wall clock stepped back past the grant", f"update leases set state='released', end_reason='client_release', ended_at_ms=3 where id={LID(7)}")
good("rejected interactive from adhoc", f"{L},state,end_reason,enqueued_at_ms,ended_at_ms) values({LID(6)},{S2},'adhoc','r6',{H},'interactive',1,0,'none','rejected','class_not_allowed',1,1)")
good("lease_waits row", f"insert into lease_waits(lease_id,reason,wait_ms) values({LID(2)},'gpu_held',60000)")
good("lease_waits grant_preparing (G-4)", f"insert into lease_waits(lease_id,reason,wait_ms) values({LID(2)},'grant_preparing',800)")
good("lease_waits fold (UPSERT adds)", f"insert into lease_waits(lease_id,reason,wait_ms) values({LID(2)},'gpu_held',500) on conflict(lease_id,reason) do update set wait_ms=wait_ms+excluded.wait_ms")
good("pause switch", f"{SW} values('pause_work',1,'alice','maintenance',1)")
good("capacity switch", f"{SW} values('cpu_capacity_tokens',10,'client-a','capacity_change',1)")
good("event", f"{EV} values({def_(1203)},1,1,'lease_granted','info',{LID(2)},{S},0,'{{\"to_state\":\"granted\"}}')")
good("confirm denied event", f"{EV} values({def_(1205)},1,1,'lease_confirm_denied','warning',{LID(2)},{S},0,'{{}}')")
good("alert event", f"{EVN} values({def_(1204)},1,1,'enforcement_error','alert',0,'{{}}')")
good("switch_changed event", f"{EVN} values({def_(1206)},1,1,'switch_changed','info',0,'{{}}')")
good("granted -> draining (pending reason)", f"update leases set state='draining', end_reason='session_expired', outcome=NULL where id={LID(2)}")
good("draining zombie marker", f"update leases set zombie_alerted_at_ms=400000 where id={LID(2)}")
good("draining -> expired", f"update leases set state='expired', ended_at_ms=9 where id={LID(2)}")
good("receipt read at lease end", f"{RC} values({LID(2)},1,7,100,5,0,0,0,9)")
good("slots receipt", f"insert into usage_receipts(lease_id,measured,held_ms,finalized_at_ms) values({LID(7)},0,1200,9)")
# V-8: a cgroup lease whose slice was gone at the end (reset) gets an unmeasured receipt with its terminal state.
good("cgroup lease expired by reset", f"{L},state,end_reason,enqueued_at_ms,granted_at_ms,ended_at_ms,mode,cpu_weight) values({LID(8)},{S},'client-c','r8',{H},'work',4,0,'none','expired','host_reboot',1,2,9,'cgroup',400)")
good("reset receipt: slice gone, counters null (V-8)", f"insert into usage_receipts(lease_id,measured,held_ms,finalized_at_ms) values({LID(8)},0,1500000,9)")
good("second daemon start", f"{DS}) values({I2},'homeserver','6f1c2a3b-4d5e-4f60-8a9b-0c1d2e3f4a5b',1234,99,'cgroup','none',0,0,5)")
good("current switches view", "select * from switches_current")

bad("unknown class", f"{L},state,enqueued_at_ms,wait_mark_boot_ms) values({LID(20)},{S},'client-c','r20',{H},'urgent',1,0,'none','queued',1,7)")
bad("empty tenant", f"{L},state,enqueued_at_ms,wait_mark_boot_ms) values({LID(21)},{S},'','r21',{H},'work',1,0,'none','queued',1,7)")
bad("interactive from adhoc, queued", f"{L},state,enqueued_at_ms,wait_mark_boot_ms) values({LID(22)},{S2},'adhoc','r22',{H},'interactive',1,0,'none','queued',1,7)")
bad("no resources", f"{L},state,enqueued_at_ms,wait_mark_boot_ms) values({LID(23)},{S},'client-c','r23',{H},'work',0,0,'none','queued',1,7)")
bad("removed column profile_key (G-16)", f"{L},state,enqueued_at_ms,wait_mark_boot_ms,profile_key) values({LID(24)},{S},'client-c','r24',{H},'work',1,0,'none','queued',1,7,'p')")
bad("removed column eligible_since_ms (G-3, G-14)", f"{L},state,enqueued_at_ms,wait_mark_boot_ms,eligible_since_ms) values({LID(29)},{S},'client-c','r29',{H},'work',1,0,'none','queued',1,7,1)")
bad("removed column wait_deadline_ms (G-3)", f"{L},state,enqueued_at_ms,wait_mark_boot_ms,wait_deadline_ms) values({LID(30)},{S},'client-c','r30',{H},'work',1,0,'none','queued',1,7,1)")
bad("duplicate request id in session", f"{L},state,enqueued_at_ms,wait_mark_boot_ms) values({LID(25)},{S},'client-c','r1',{H},'work',1,0,'none','queued',1,7)")
bad("id with dashes removed", f"{L},state,enqueued_at_ms,wait_mark_boot_ms) values('0193a6f02a007b119c220d33e44f0099',{S},'client-c','r26',{H},'work',1,0,'none','queued',1,7)")
bad("uppercase id", f"{L},state,enqueued_at_ms,wait_mark_boot_ms) values(upper({LID(27)}),{S},'client-c','r27',{H},'work',1,0,'none','queued',1,7)")
bad("removed column parent_lease_id", f"{L},state,enqueued_at_ms,wait_mark_boot_ms,parent_lease_id) values({LID(28)},{S},'client-c','r28',{H},'work',0,0,'exclusive','queued',1,7,{LID(3)})")
bad("queued without wait mark (V-12)", f"{L},state,enqueued_at_ms) values({LID(31)},{S},'client-c','r31',{H},'work',1,0,'none','queued',1)")
bad("granted keeps its wait mark (V-12)", f"update leases set state='granted', granted_at_ms=2, mode='slots' where id={LID(5)}")
bad("verified_epoch on a slots grant (V-13)", f"update leases set verified_epoch=1 where id={LID(3)}")
bad("verified_epoch of an unknown start (V-13)", f"update leases set verified_epoch=99 where id={LID(2)}")
bad("confirm on queued lease",f"update leases set confirmed_at_ms=5 where id={LID(1)}")
bad("removed end_reason parent_ended", f"update leases set state='released', end_reason='parent_ended', ended_at_ms=5 where id={LID(3)}")
bad("granted without grant columns", f"update leases set state='granted' where id={LID(1)}")
bad("expired with client_release", f"update leases set state='expired', end_reason='client_release', ended_at_ms=5 where id={LID(3)}")
bad("draining with final-only reason", f"update leases set state='draining', end_reason='wait_timeout' where id={LID(3)}")
bad("draining without reason", f"update leases set state='draining' where id={LID(3)}")
bad("terminal without end_reason", f"update leases set state='cancelled', ended_at_ms=5 where id={LID(1)}")
bad("cancelled with granted_at", f"update leases set state='cancelled', end_reason='client_cancel', ended_at_ms=5 where id={LID(3)}")
bad("queued with end_reason", f"update leases set end_reason='client_cancel' where id={LID(1)}")
bad("old outcome yielded", f"update leases set outcome='yielded' where id={LID(3)}")
bad("slots grant with weight", f"update leases set cpu_weight=200 where id={LID(3)}")
bad("mem_high without mem_max", f"update leases set mem_max_mib=NULL where id={LID(2)}")
bad("zombie marker on granted", f"update leases set zombie_alerted_at_ms=1 where id={LID(3)}")
bad("lease_waits unknown reason", f"insert into lease_waits(lease_id,reason,wait_ms) values({LID(1)},'borrow_cap',5)")
bad("lease_waits zero", f"insert into lease_waits(lease_id,reason,wait_ms) values({LID(1)},'cpu_capacity',0)")
bad("pause value 2", f"{SW} values('pause_bg',2,'alice','maintenance',1)")
bad("removed switch key cpu_overcommit_pct", f"{SW} values('cpu_overcommit_pct',150,'alice','test',1)")
bad("config key as switch wait_alert_s (G-16)", f"{SW} values('wait_alert_s',14400,'alice','test',1)")
bad("config key as switch mem_reserve_mib (G-16)", f"{SW} values('mem_reserve_mib',8192,'alice','test',1)")
bad("capacity 0", f"{SW} values('cpu_capacity_tokens',0,'alice','test',1)")
bad("capacity 300", f"{SW} values('cpu_capacity_tokens',300,'alice','test',1)")
A = ["''", "'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa'", "'client.a'", "'client/a'", "'client\\\\a'", "'client'||char(0)||'a'"]
bad("empty actor", f"{SW} values('pause_bg',1,{A[0]},'maintenance',1)")
bad("actor over 64 characters", f"{SW} values('pause_bg',1,{A[1]},'maintenance',1)")
bad("actor with a dot", f"{SW} values('pause_bg',1,{A[2]},'maintenance',1)")
bad("actor with a slash", f"{SW} values('pause_bg',1,{A[3]},'maintenance',1)")
bad("actor with a backslash", f"{SW} values('pause_bg',1,{A[4]},'maintenance',1)")
bad("actor with a NUL", f"{SW} values('pause_bg',1,{A[5]},'maintenance',1)")
bad("event update", "update events set kind='lease_released' where seq=1")
bad("event bad kind", f"{EVN} values({def_(1301)},1,1,'loan_opened','info',0,'{{}}')")
bad("removed event kind paused", f"{EVN} values({def_(1306)},1,1,'paused','info',0,'{{}}')")
bad("lease event without session", f"insert into events(id,at_ms,epoch,kind,severity,lease_id,contract_minor,payload_json) values({def_(1302)},1,1,'hold_overdue','warning',{LID(2)},0,'{{}}')")
bad("confirm denied as info", f"{EV} values({def_(1305)},1,1,'lease_confirm_denied','info',{LID(2)},{S},0,'{{}}')")
bad("event wrong severity", f"{EVN} values({def_(1303)},1,1,'enforcement_error','info',0,'{{}}')")
bad("event payload not object", f"{EVN} values({def_(1304)},1,1,'switch_changed','info',0,'[1]')")
bad("session closed by ttl", f"update sessions set state='closed', end_reason='ttl_elapsed', ended_at_ms=5 where id={S}")
bad("peer_exited on unbound session", f"update sessions set state='expired', end_reason='peer_exited', ended_at_ms=5 where id={S}")
bad("bound session without peer", f"update sessions set peer_pid=NULL, peer_start_ticks=NULL where id={S2}")
bad("session active with end", f"update sessions set ended_at_ms=5 where id={S}")
bad("slots start with manager", f"{DS}) values('0193a5c0-0000-7000-8000-000000000003','h','6f1c2a3b-4d5e-4f60-8a9b-0c1d2e3f4a5b',1,1,'slots','none',0,0,1)")
bad("duplicate instance_id (G-13)", f"{DS}) values({I1},'homeserver','6f1c2a3b-4d5e-4f60-8a9b-0c1d2e3f4a5b',1234,99,'cgroup','none',0,0,7)")
bad("start without instance_id (G-13)", "insert into daemon_starts(host_id,boot_id,mode,reset_cause,contract_minor,contract_patch,started_at_ms) values('h','6f1c2a3b-4d5e-4f60-8a9b-0c1d2e3f4a5b','slots','none',0,0,1)")
bad("receipt unmeasured with cpu", f"insert into usage_receipts(lease_id,measured,held_ms,cpu_usec,finalized_at_ms) values({LID(3)},0,1,100,9)")
bad("receipt measured without mem events", f"insert into usage_receipts(lease_id,measured,held_ms,cpu_usec,mem_peak_bytes,finalized_at_ms) values({LID(3)},1,1,100,5,9)")
bad("removed receipt column cpu_cores_p90_milli (G-16)", f"insert into usage_receipts(lease_id,measured,held_ms,cpu_cores_p90_milli,finalized_at_ms) values({LID(3)},0,1,5,9)")
bad("removed table usage (G-16)", f"insert into usage(lease_id,sampled_at_ms) values({LID(1)},10)")

db.executescript(down)
names = [row[0] for row in db.execute("select name from sqlite_master")]
left = sum(1 for name in names if not name.startswith("sqlite_"))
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
for (table,) in db2.execute("select name from sqlite_master where type='table'"):
    if table.startswith("sqlite_"):
        continue
    sql = flat(db2.execute("select sql from sqlite_master where name=?", (table,)).fetchone()[0])
    tables[table] = sql
    for col in db2.execute(f"pragma table_info({table})"):
        if col[2] == "TEXT":
            print(f"  text column {table}.{col[1]}: {'enum CHECK' if in_list(sql, col[1]) else 'non-enum (id/label/opaque key/evidence)'}")

# Enum CHECKs must equal the contract enums.
common = json.loads((mig.parents[2] / "contracts" / "v1" / "common.schema.json").read_text())["$defs"]
event_kinds = json.loads((mig.parents[2] / "contracts" / "v1" / "event.schema.json").read_text())["$defs"]["kind"]["enum"]
pairs = [("sessions", "state", common["session_state"]["enum"]),
         ("sessions", "end_reason", common["session_end_reason"]["enum"]),
         ("leases", "class", common["class"]["enum"]), ("leases", "gpu", common["gpu"]["enum"]),
         ("leases", "state", common["lease_state"]["enum"]), ("leases", "end_reason", common["end_reason"]["enum"]),
         ("leases", "outcome", common["outcome"]["enum"]), ("leases", "mode", common["mode"]["enum"]),
         ("daemon_starts", "mode", common["mode"]["enum"]), ("lease_waits", "reason", common["wait_reason"]["enum"]),
         ("events", "kind", event_kinds), ("events", "severity", common["severity"]["enum"]),
         ("switches", "key", common["switch_key"]["enum"]),
         ("switches", "reason_code", common["reason_code"]["enum"])]
for table, col, enum in pairs:
    got = in_list(tables[table], col)
    same = got is not None and sorted(got) == sorted(enum)
    if not same:
        fails += 1
    print(("ok  " if same else "FAIL"), f"enum {table}.{col} = contract ({len(enum)} values)")
sys.exit(1 if fails or left else 0)
