import re
import sys

test = "?"
for line in open(sys.argv[1], errors="replace"):
    m = re.match(r"\s*=== (?:RUN|CONT|NAME|PAUSE)\s+(\S+)", line)
    if m:
        test = m.group(1)
    m = re.search(r"\.go:\d+: (\S+) log:", line)
    if m:
        name = m.group(1)
    m = re.search(r"Cycle (\d+) complete \(([\d.]+)s\)", line)
    if m and re.search("ChartPattern|HTFFilter", test):
        print(f"CYCLE test={test} run={name} seconds={m.group(2)}")
