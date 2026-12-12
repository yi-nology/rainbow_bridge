#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""Gosec 排除清单三方一致性校验（配置 <-> 文档 <-> 基线）。

被测物:
  .gosec.json                          —— gosec 实际读取的排除配置
  docs/security/gosec-exclusions.md    —— 人类可读的逐条理由
  docs/security/gosec-baseline.json    —— 取数时刻的发现快照（逐条 file/line/rule）

用法:
  python3 script/check-gosec-exclusions.py              # 只校验
  python3 script/check-gosec-exclusions.py --self-test  # 校验 + 变异自证

判据（任一不成立即判红）:
  1. 配置结构合法：path 可编译成正则；rules 为 G\d{3}。
  2. 基线结构合法：total 与实际条数一致；per-rule 计数一致。
  3. 覆盖完整：基线里每一条发现都被某条排除覆盖（path 正则命中文件 + rules 含该规则）。
  4. 无空排除：每条排除至少覆盖基线里一条发现。
  5. 规则集三方一致：配置 / 文档 / 基线的规则集合完全相同。
  6. 路径逐条一致：文档「路径正则」列 == 配置里该规则的全部 path。
  7. 范围一致：文档标「全仓」的规则，配置路径必须恰为 .*；标「路径级」的反之。
  8. 条数一致：文档「条数」列 == 基线该规则的条数。
  9. 文档不可掏空：分类 / 排除理由 / 证据三列不得为空。

自证：--self-test 对三者各注入一种变异，断言每种都被判红
      （判据的「牙齿」在 CI 里自证，不靠人相信）。
"""
from __future__ import annotations

import copy
import json
import re
import sys
from collections import Counter
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
CONFIG_PATH = ROOT / ".gosec.json"
DOC_PATH = ROOT / "docs" / "security" / "gosec-exclusions.md"
BASELINE_PATH = ROOT / "docs" / "security" / "gosec-baseline.json"

RULE_RX = re.compile(r"^G\d{3}$")
CODE_SPAN_RX = re.compile(r"`([^`]+)`")
DOC_ROW_RX = re.compile(r"^\|\s*(G\d{3})\s*\|")
REPO_WIDE_PATH = ".*"
SCOPE_REPO = "全仓"
SCOPE_PATH = "路径级"


SECTION_RX = re.compile(r"^#{2,3}\s+(.*)$")


def parse_doc(text):
    """Parse the machine-readable rule table out of the exclusion document.

    Only the "排除清单" section is parsed; other tables in the document
    (for example the "如何收紧" table) are not part of the contract.
    """
    rows = []
    section = ""
    for raw in text.splitlines():
        line = raw.strip()
        heading = SECTION_RX.match(line)
        if heading:
            section = heading.group(1)
            continue
        if "排除清单" not in section:
            continue
        if not DOC_ROW_RX.match(line):
            continue
        cells = [c.strip() for c in line.strip("|").split("|")]
        if len(cells) < 7:
            raise ValueError("排除清单表格列数不足（需要 7 列）：" + line)
        count = cells[1]
        if not count.isdigit():
            raise ValueError("排除清单表格的条数列不是整数：" + line)
        rows.append({
            "rule": cells[0],
            "count": int(count),
            "scope": cells[2],
            "paths": CODE_SPAN_RX.findall(cells[3]),
            "category": cells[4],
            "reason": cells[5],
            "evidence": cells[6],
        })
    return rows


def load_inputs():
    config = json.loads(CONFIG_PATH.read_text(encoding="utf-8"))
    doc_rows = parse_doc(DOC_PATH.read_text(encoding="utf-8"))
    baseline = json.loads(BASELINE_PATH.read_text(encoding="utf-8"))
    return config, doc_rows, baseline


def entry_covers(entry, finding):
    """Mirror gosec: path is an unanchored regex over the file path."""
    path = entry.get("path")
    rules = entry.get("rules") or []
    if finding.get("rule") not in rules:
        return False
    if not isinstance(path, str):
        return False
    try:
        return re.search(path, finding.get("file", "")) is not None
    except re.error:
        return False


def check(config, doc_rows, baseline):
    errors = []

    entries = config.get("exclude-rules")
    if not isinstance(entries, list) or not entries:
        errors.append("配置错误: .gosec.json 缺少非空的 exclude-rules 数组")
        return errors
    for idx, entry in enumerate(entries):
        if not isinstance(entry, dict):
            errors.append("配置错误: exclude-rules[%d] 不是对象" % idx)
            continue
        path = entry.get("path")
        rules = entry.get("rules")
        if not isinstance(path, str) or not path:
            errors.append("配置错误: exclude-rules[%d].path 缺失或为空" % idx)
        else:
            try:
                re.compile(path)
            except re.error as exc:
                errors.append("配置错误: exclude-rules[%d].path 不是合法正则（%s）" % (idx, exc))
        if not isinstance(rules, list) or not rules:
            errors.append("配置错误: exclude-rules[%d].rules 缺失或为空" % idx)
        else:
            for rule in rules:
                if not isinstance(rule, str) or not RULE_RX.match(rule):
                    errors.append("配置错误: exclude-rules[%d].rules 含非法规则号 %r" % (idx, rule))

    findings = baseline.get("findings")
    if not isinstance(findings, list):
        errors.append("基线错误: findings 不是数组")
        return errors
    if baseline.get("total") != len(findings):
        errors.append("基线错误: total=%r 与实际条数 %d 不一致" % (baseline.get("total"), len(findings)))
    rule_counts = Counter(f.get("rule") for f in findings)
    declared = baseline.get("rules") or {}
    if dict(rule_counts) != {k: v for k, v in declared.items()}:
        errors.append("基线错误: rules 计数与 findings 实际计数不一致")
    for finding in findings:
        if not finding.get("file") or not finding.get("rule"):
            errors.append("基线错误: 存在缺 file / rule 的发现条目")
            break

    config_paths = {}
    for entry in entries:
        for rule in (entry.get("rules") or []):
            config_paths.setdefault(rule, []).append(entry.get("path"))

    uncovered = [f for f in findings if not any(entry_covers(e, f) for e in entries)]
    if uncovered:
        errors.append("覆盖缺失: %d 条基线发现没有被 .gosec.json 覆盖（例: %s:%s %s）"
                      % (len(uncovered), uncovered[0].get("file"), uncovered[0].get("line"), uncovered[0].get("rule")))

    for entry in entries:
        if not any(entry_covers(entry, f) for f in findings):
            errors.append("空排除: exclude-rules 条目 path=%r rules=%r 没有覆盖任何基线发现"
                          % (entry.get("path"), entry.get("rules")))

    config_rules = set(config_paths)
    doc_rules = set(row["rule"] for row in doc_rows)
    base_rules = set(rule_counts)
    if doc_rules != config_rules:
        errors.append("规则集不一致(配置 vs 文档): 仅配置有 %s，仅文档有 %s"
                      % (sorted(config_rules - doc_rules), sorted(doc_rules - config_rules)))
    if base_rules != config_rules:
        errors.append("规则集不一致(配置 vs 基线): 仅配置有 %s，仅基线有 %s"
                      % (sorted(config_rules - base_rules), sorted(base_rules - config_rules)))

    for rule, count in Counter(row["rule"] for row in doc_rows).items():
        if count > 1:
            errors.append("文档重复: 规则 %s 在排除清单里出现 %d 次" % (rule, count))

    for row in doc_rows:
        rule = row["rule"]
        doc_set = set(row["paths"])
        cfg_set = set(config_paths.get(rule, []))
        if doc_set != cfg_set:
            errors.append("路径不一致: 规则 %s 文档路径 %s != 配置路径 %s"
                          % (rule, sorted(doc_set), sorted(cfg_set)))
        if row["scope"] == SCOPE_REPO:
            if cfg_set != {REPO_WIDE_PATH}:
                errors.append("范围不一致: 规则 %s 标为全仓，但配置路径不是 %s" % (rule, REPO_WIDE_PATH))
        elif row["scope"] == SCOPE_PATH:
            if cfg_set == {REPO_WIDE_PATH}:
                errors.append("范围不一致: 规则 %s 标为路径级，但配置路径是全仓 %s" % (rule, REPO_WIDE_PATH))
        else:
            errors.append("范围不一致: 规则 %s 的范围列取值非法 %r（应为 %s 或 %s）"
                          % (rule, row["scope"], SCOPE_REPO, SCOPE_PATH))
        expected = rule_counts.get(rule)
        if expected is not None and row["count"] != expected:
            errors.append("条数不符: 规则 %s 文档写 %d，基线是 %d" % (rule, row["count"], expected))
        for field in ("category", "reason", "evidence"):
            if not row[field]:
                errors.append("文档缺内容: 规则 %s 的 %s 列为空" % (rule, field))

    return errors


def self_test(config, doc_rows, baseline):
    """Mutation self-proof: every deliberate break must be caught."""
    failures = []

    def expect_detected(name, mutate, must_hit):
        c, d, b = copy.deepcopy(config), copy.deepcopy(doc_rows), copy.deepcopy(baseline)
        mutate(c, d, b)
        errs = check(c, d, b)
        if not errs:
            failures.append("变异未被判红: %s" % name)
            return
        if not any(must_hit in e for e in errs):
            failures.append("变异判红了但没命中预期判据: %s -> %s" % (name, errs))

    def drop_entry(c, d, b):
        c["exclude-rules"] = [e for e in c["exclude-rules"] if "G101" not in (e.get("rules") or [])]

    def add_dead_entry(c, d, b):
        c["exclude-rules"].append({"path": "no/such/dir/.*", "rules": ["G999"]})

    def bump_doc_count(c, d, b):
        for row in d:
            if row["rule"] == "G115":
                row["count"] += 1

    def change_doc_path(c, d, b):
        for row in d:
            if row["rule"] == "G703":
                row["paths"] = ["biz/.*"]

    def drop_doc_row(c, d, b):
        for row in list(d):
            if row["rule"] == "G706":
                d.remove(row)

    def clear_rule_baseline(c, d, b):
        b["findings"] = [f for f in b["findings"] if f.get("rule") != "G101"]
        b["total"] = len(b["findings"])
        b["rules"] = dict(Counter(f.get("rule") for f in b["findings"]))

    def break_regex(c, d, b):
        c["exclude-rules"][0]["path"] = "[unclosed"

    def empty_reason(c, d, b):
        for row in d:
            if row["rule"] == "G104":
                row["reason"] = ""

    cases = [
        ("删掉 G101 的排除", drop_entry, "覆盖缺失"),
        ("加一条不生效的排除", add_dead_entry, "空排除"),
        ("文档条数被改大", bump_doc_count, "条数不符"),
        ("文档路径与配置不一致", change_doc_path, "路径不一致"),
        ("文档缺一行", drop_doc_row, "规则集不一致"),
        ("基线里某规则被清空", clear_rule_baseline, "空排除"),
        ("配置里写非法正则", break_regex, "配置错误"),
        ("文档理由被掏空", empty_reason, "文档缺内容"),
    ]
    for name, mutate, must_hit in cases:
        expect_detected(name, mutate, must_hit)
    return failures, len(cases)


def main(argv):
    if not CONFIG_PATH.exists() or not DOC_PATH.exists() or not BASELINE_PATH.exists():
        print("✗ 被测物缺失: 配置/文档/基线必须同时存在")
        return 1
    try:
        config, doc_rows, baseline = load_inputs()
    except Exception as exc:  # noqa: BLE001 - 解析失败即判红
        print("✗ 解析失败: %s" % exc)
        return 1

    errors = check(config, doc_rows, baseline)
    self_failures = []
    cases = 0
    if "--self-test" in argv:
        self_failures, cases = self_test(config, doc_rows, baseline)

    if errors:
        print("✗ GOSEC-EXCLUSIONS-CHECK 判红，共 %d 项：" % len(errors))
        for err in errors:
            print("  - %s" % err)
    if self_failures:
        print("✗ 变异自证失败，共 %d 项：" % len(self_failures))
        for err in self_failures:
            print("  - %s" % err)

    if errors or self_failures:
        return 1

    entries = config.get("exclude-rules") or []
    print("OK GOSEC-EXCLUSIONS-CHECK: 配置 %d 条 / 规则 %d 条 / 基线 %d 条发现 / 文档 %d 行，判据全部成立"
          % (len(entries), len({r for e in entries for r in (e.get("rules") or [])}),
             baseline.get("total", 0), len(doc_rows)))
    if "--self-test" in argv:
        print("OK 变异自证: %d 种变异全部被判红" % cases)
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
