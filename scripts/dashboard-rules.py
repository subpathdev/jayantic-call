#!/usr/bin/env python3
"""Prints the queries of a Grafana dashboard JSON as a Prometheus rule file, so that
`promtool check rules` can check that they parse. Grafana variables are replaced by values."""
import json
import sys

dash = json.load(open(sys.argv[1]))
print("groups:\n- name: dashboard\n  rules:")
n = 0
for panel in dash["spec"]["panels"]:
    for target in panel.get("targets", []):
        expr = (target["expr"].replace("$__rate_interval", "5m").replace("$__interval", "5m").replace("$job", ".+"))
        print(f"  - record: q{n}\n    expr: '{expr}'")
        n += 1
