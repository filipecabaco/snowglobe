#!/usr/bin/env python3
"""numpy, pandas and Rich, as the example has them."""
import io

import numpy as np
import pandas as pd
from rich.console import Console
from rich.syntax import Syntax
from rich.table import Table

rng = np.random.default_rng(1)
frame = pd.DataFrame({"group": rng.integers(0, 5, 2000), "x": rng.normal(size=2000)})
means = frame.groupby("group")["x"].agg(["mean", "count"])
frame = pd.read_csv(io.StringIO(frame.to_csv(index=False))).sort_values("x")
console = Console(file=io.StringIO(), force_terminal=True)
table = Table("group", "mean", "count")
for group, row in means.iterrows():
    table.add_row(str(group), f"{row['mean']:.3f}", str(int(row["count"])))
console.print(table)
console.print(Syntax(open(__file__).read(), "python"))
print(len(console.file.getvalue()) > 1000, int(means["count"].sum()), np.linalg.det(np.eye(20)))
