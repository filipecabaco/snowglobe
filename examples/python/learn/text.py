#!/usr/bin/env python3
"""Text and data as scripts handle them: JSON, CSV, regular expressions, dates, hashes, compression."""
import collections, csv, datetime, hashlib, io, json, re, zlib

rows = [{"id": i, "name": f"user {i}", "score": i * 7 % 101 / 3, "tags": ["a", "b"][: i % 3]} for i in range(4000)]
text = json.dumps(rows)
assert json.loads(text) == rows
out = io.StringIO()
writer = csv.DictWriter(out, ["id", "name", "score"], extrasaction="ignore")
writer.writeheader()
writer.writerows(rows)
assert sum(1 for _ in csv.DictReader(io.StringIO(out.getvalue()))) == len(rows)
words = collections.Counter(w.lower() for w in re.findall(r"[a-zA-Z]+", text))
start = datetime.date(2024, 1, 1)
days = [(start + datetime.timedelta(days=i)).isoformat() for i in range(3000)]
assert sorted(days, reverse=True)[0] == days[-1]
assert zlib.decompress(zlib.compress(text.encode())) == text.encode()
print(words.most_common(3), hashlib.sha256(text.encode()).hexdigest()[:8], re.sub(r"\d+", "#", days[0]))
