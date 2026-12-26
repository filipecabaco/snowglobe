#!/usr/bin/env python3
"""Programs that wait: asyncio, threads, subprocesses, files, sqlite."""
import asyncio, pathlib, queue, sqlite3, subprocess, tempfile, threading


async def worker(inbox, results):
    while (n := await inbox.get()) is not None:
        await asyncio.sleep(0)
        results.append(n * 2)


async def main():
    inbox, results = asyncio.Queue(20), []
    async with asyncio.TaskGroup() as tasks:
        for _ in range(4):
            tasks.create_task(worker(inbox, results))
        for n in [*range(3000), *[None] * 4]:
            await inbox.put(n)
    return sum(results)


print(asyncio.run(main()))
jobs = queue.Queue()
threads = [threading.Thread(target=lambda: [jobs.put(i) for i in range(500)]) for _ in range(4)]
for t in threads:
    t.start()
for t in threads:
    t.join()
with tempfile.TemporaryDirectory() as d:
    for i in range(100):
        (pathlib.Path(d) / f"{i}.txt").write_text(f"line {i}\n" * 20)
    lines = sum(len(p.read_text().splitlines()) for p in pathlib.Path(d).glob("*.txt"))
db = sqlite3.connect(":memory:")
db.execute("create table t (id integer primary key, name text)")
db.executemany("insert into t (name) values (?)", ((f"n{i % 50}",) for i in range(3000)))
top = db.execute("select name, count(*) c from t group by name order by c desc, name limit 1").fetchone()
print(jobs.qsize(), lines, top, subprocess.run(["echo", "done"], capture_output=True, text=True).stdout.strip())
