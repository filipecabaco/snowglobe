#!/usr/bin/env python3
"""The interpreter itself: classes, closures, generators, exceptions, loops, big integers, pattern matching."""
import dataclasses, enum, functools, heapq, itertools, math


class Kind(enum.Enum):
    LEAF = 1
    NODE = 2


@dataclasses.dataclass(order=True)
class Item:
    cost: float
    name: str = dataclasses.field(compare=False)
    kind: Kind = Kind.LEAF


@functools.lru_cache(None)
def fib(n):
    return n if n < 2 else fib(n - 1) + fib(n - 2)


def primes(limit):
    sieve = bytearray([1]) * limit
    for i in range(2, math.isqrt(limit) + 1):
        if sieve[i]:
            sieve[i * i :: i] = bytes(len(range(i * i, limit, i)))
    return (i for i in range(2, limit) if sieve[i])


def describe(value):
    match value:
        case Item(kind=Kind.NODE, name=name):
            return name
        case {"x": x} | [x, *_]:
            return str(x)
    raise ValueError(value)


total = 0
for i in range(300_000):
    total += i * i % 7
    if i & 1:
        total ^= i
heap = [Item(math.sin(i), f"n{i}", Kind.NODE if i % 2 else Kind.LEAF) for i in range(5000)]
heapq.heapify(heap)
names = []
while heap:
    try:
        names.append(describe(heapq.heappop(heap)))
    except ValueError as e:
        names.append(repr(e)[:5])
groups = {k: len(list(g)) for k, g in itertools.groupby(sorted(names, key=len), key=len)}
print(total, sum(primes(100_000)), len(str(fib(400) ** 50)), describe({"x": 1}), describe([2, 3]), groups)
