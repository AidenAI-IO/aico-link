"""Test plan, execution and report for one board.

A run is an ordered list of steps. Each step reports result items
(PASS/WARN/FAIL/SKIP with a message); its status is the worst item. A step
whose prerequisites did not pass is skipped. Everything that happens is also
published as an event, which the web page renders live.
"""
import datetime
import itertools
import json
import os
import threading
import time
import traceback

RESULTS = ("PASS", "WARN", "FAIL", "SKIP")
RANK = {"pass": 0, "skip": 1, "warn": 2, "fail": 3}
# Station-wide, so an answer from a page that has not seen a new run start
# cannot match one of that run's prompts.
PROMPT_IDS = itertools.count(1)


class StepFailed(Exception):
    """End the current step with a FAIL item."""


class Step:
    def __init__(self, step_id, title, group, weight, func, requires=(), description=""):
        self.id = step_id
        self.title = title
        self.group = group
        self.weight = weight
        self.func = func
        self.requires = tuple(requires)
        self.description = description
        self.status = "pending"
        self.detail = ""
        self.progress = 0.0
        self.items = []
        self.started = None
        self.finished = None

    def counts(self):
        counts = {result: 0 for result in RESULTS}
        for item in self.items:
            counts[item["result"]] += 1
        return counts

    def final_status(self):
        worst = "pass"
        counts = self.counts()
        if counts["FAIL"]:
            worst = "fail"
        elif counts["WARN"]:
            worst = "warn"
        elif counts["SKIP"] and not counts["PASS"]:
            worst = "skip"
        return worst

    def public(self):
        return {
            "id": self.id, "title": self.title, "group": self.group,
            "description": self.description, "status": self.status,
            "detail": self.detail, "progress": round(self.progress, 3),
            "counts": self.counts(),
        }


class EventBus:
    """Event history of the current run.

    Listeners ask for the events after a sequence number within a generation;
    a new run starts a new generation, and a listener of an older one then
    receives the new history from the start.
    """

    def __init__(self):
        self._events = []
        self._generation = 0
        self._cond = threading.Condition()

    def publish(self, event):
        with self._cond:
            event["seq"] = len(self._events)
            event.setdefault("time", time.time())
            self._events.append(event)
            self._cond.notify_all()

    def after(self, generation, seq, timeout):
        """Return (generation, events) after seq, waiting up to timeout for new ones."""
        with self._cond:
            if generation == self._generation and len(self._events) <= seq:
                self._cond.wait(timeout)
            if generation != self._generation:
                return self._generation, list(self._events)
            return self._generation, self._events[seq:]

    def reset(self):
        with self._cond:
            self._events = []
            self._generation += 1
            self._cond.notify_all()


class Reporter:
    """What a step function uses to report results and progress."""

    def __init__(self, run, step):
        self._run = run
        self._step = step

    def item(self, result, message, detail=None):
        assert result in RESULTS, result
        entry = {"result": result, "message": message}
        if detail:
            entry["detail"] = detail
        self._step.items.append(entry)
        self._run.bus.publish({"type": "item", "step": self._step.id, **entry})

    def passed(self, message, detail=None):
        self.item("PASS", message, detail)

    def warn(self, message, detail=None):
        self.item("WARN", message, detail)

    def fail(self, message, detail=None):
        self.item("FAIL", message, detail)

    def skip(self, message, detail=None):
        self.item("SKIP", message, detail)

    def detail(self, text):
        self._step.detail = text
        self._run.publish_step(self._step)

    def progress(self, fraction):
        self._step.progress = max(0.0, min(1.0, fraction))
        self._run.publish_step(self._step)

    def log(self, stream, line):
        self._run.log(stream, line)

    def cancelled(self):
        return self._run.cancel_requested.is_set()

    def ask(self, kind, text):
        """Show an operator prompt and wait for the answer.

        kind "enter" is answered with "" (继续), "yesno" with "y" or "n";
        None means the run was stopped while waiting.
        """
        return self._run.ask(self._step, kind, text)

    def notice(self, text):
        """Show an operator instruction that needs no answer (clear_notice ends it)."""
        self._run.bus.publish({"type": "prompt", "step": self._step.id, "kind": "info", "text": text})

    def clear_notice(self):
        self._run.bus.publish({"type": "prompt", "step": self._step.id, "kind": "none", "text": ""})

    def count(self, result):
        return sum(1 for item in self._step.items if item["result"] == result)


class Run:
    def __init__(self, steps, context, bus, report_dir):
        self.steps = steps
        self.context = context
        self.bus = bus
        self.report_dir = report_dir
        self.cancel_requested = threading.Event()
        self.started = time.time()
        self.finished = None
        self.verdict = None
        self._log_file = None
        self._prompt_cond = threading.Condition()
        self._prompt_open = None
        self._answer = None

    # ------------------------------------------------------------ events

    def overall_progress(self):
        total = sum(step.weight for step in self.steps) or 1
        done = 0.0
        for step in self.steps:
            if step.status in ("pass", "warn", "fail", "skip"):
                done += step.weight
            elif step.status == "running":
                done += step.weight * step.progress
        return done / total

    def publish_step(self, step):
        self.bus.publish({"type": "step", "step": step.public(),
                          "progress": round(self.overall_progress(), 4)})

    def log(self, stream, line):
        if self._log_file:
            self._log_file.write(f"[{stream}] {line}\n")
            self._log_file.flush()
        self.bus.publish({"type": "log", "stream": stream, "line": line})

    # ------------------------------------------------------------ operator

    def ask(self, step, kind, text):
        with self._prompt_cond:
            prompt_id = self._prompt_open = next(PROMPT_IDS)
            self._answer = None
        self.log("host", f"operator prompt: {text}")
        self.bus.publish({"type": "prompt", "step": step.id, "kind": kind, "text": text, "id": prompt_id})
        with self._prompt_cond:
            while self._answer is None and not self.cancel_requested.is_set():
                self._prompt_cond.wait(0.25)
            answer, self._answer, self._prompt_open = self._answer, None, None
        self.bus.publish({"type": "prompt", "step": step.id, "kind": "none", "text": ""})
        self.log("host", "operator answer: " + ("(stopped)" if answer is None else {"": "继续", "y": "是", "n": "否"}[answer]))
        return answer

    def answer(self, prompt_id, value):
        """Answer the open prompt; False when it is not open or already answered."""
        if value not in ("", "y", "n"):
            raise ValueError("invalid answer")
        with self._prompt_cond:
            if self._prompt_open is None or prompt_id != self._prompt_open or self._answer is not None:
                return False
            self._answer = value
            self._prompt_cond.notify_all()
        return True

    # ------------------------------------------------------------ execution

    def execute(self):
        os.makedirs(self.report_dir, exist_ok=True)
        self._log_file = open(os.path.join(self.report_dir, "run.log"), "a", encoding="utf-8")
        self.context["report_dir"] = self.report_dir
        self.bus.publish({"type": "plan", "steps": [step.public() for step in self.steps],
                          "report_dir": self.report_dir, "started": self.started,
                          "settings": self.context.get("public_settings", {})})
        by_id = {step.id: step for step in self.steps}
        try:
            for step in self.steps:
                missing = [by_id[r].title for r in step.requires
                           if r in by_id and by_id[r].status not in ("pass", "warn")]
                reporter = Reporter(self, step)
                if self.cancel_requested.is_set():
                    step.status = "running"
                    reporter.skip("已停止：操作员中止了检测")
                    self._finish_step(step)
                    continue
                if missing:
                    step.status = "running"
                    reporter.skip("前置项目未通过：" + "、".join(missing))
                    self._finish_step(step)
                    continue
                step.status = "running"
                step.started = time.time()
                self.publish_step(step)
                self.log("host", f"== {step.title} ==")
                try:
                    step.func(self.context, reporter)
                except StepFailed as exc:
                    reporter.fail(str(exc))
                except Exception as exc:  # a bug or an unexpected device state
                    reporter.fail(f"检测程序异常：{exc}", traceback.format_exc())
                if not step.items:
                    reporter.passed("完成")
                self._finish_step(step)
        finally:
            cleanup = self.context.get("cleanup") or []
            for func in reversed(cleanup):
                try:
                    func()
                except Exception as exc:
                    self.log("host", f"cleanup failed: {exc}")
            self.finished = time.time()
            summary = self.summary()
            try:
                self._write_report(summary)
            except OSError as exc:  # e.g. a full disk: the run still has to end on the page
                summary["report_error"] = f"报告没有保存：{exc}"
                self.bus.publish({"type": "log", "stream": "host", "line": f"report not saved: {exc}"})
            self.bus.publish({"type": "done", **summary})
            try:
                self._log_file.close()
            except OSError:
                pass
            self._log_file = None

    def _finish_step(self, step):
        step.status = step.final_status()
        step.detail = ""  # the page shows the step description again
        step.progress = 1.0
        step.finished = time.time()
        self.publish_step(step)

    # ------------------------------------------------------------ report

    def summary(self):
        counts = {result: 0 for result in RESULTS}
        failures = []
        warnings = []
        for step in self.steps:
            for result, number in step.counts().items():
                counts[result] += number
            for item in step.items:
                if item["result"] == "FAIL":
                    failures.append({"step": step.title, "message": item["message"]})
                elif item["result"] == "WARN":
                    warnings.append({"step": step.title, "message": item["message"]})
        if self.cancel_requested.is_set():
            verdict = "ABORTED"
        elif counts["FAIL"]:
            verdict = "FAIL"
        else:
            verdict = "PASS"
        self.verdict = verdict
        return {
            "verdict": verdict,
            "counts": counts,
            "failures": failures,
            "warnings": warnings,
            "steps": [step.public() for step in self.steps],
            "duration_s": round((self.finished or time.time()) - self.started, 1),
            "report_dir": self.report_dir,
            "board": self.context.get("board_info", {}),
        }

    def _write_report(self, summary):
        settings = self.context.get("public_settings", {})
        report = {
            "tool": "aico-link smt-test",
            "started": datetime.datetime.fromtimestamp(self.started).isoformat(timespec="seconds"),
            "finished": datetime.datetime.fromtimestamp(self.finished).isoformat(timespec="seconds"),
            "settings": settings,
            **summary,
            "steps": [{**step.public(), "items": step.items} for step in self.steps],
        }
        self._write_file("report.json", json.dumps(report, ensure_ascii=False, indent=2))
        lines = [
            f"Aico Link SMT test  {report['started']} -> {report['finished']}  ({summary['duration_s']} s)",
            f"label: {settings.get('label') or '-'}",
            f"RESULT: {summary['verdict']}  pass={summary['counts']['PASS']} warn={summary['counts']['WARN']} "
            f"fail={summary['counts']['FAIL']} skip={summary['counts']['SKIP']}",
            "",
        ]
        for step in self.steps:
            lines.append(f"[{step.status.upper():4}] {step.title}")
            for item in step.items:
                lines.append(f"    [{item['result']}] {item['message']}")
        self._write_file("summary.txt", "\n".join(lines) + "\n")

    def _write_file(self, name, text):
        """Write a report file whole or not at all: a partial one is left as .tmp."""
        path = os.path.join(self.report_dir, name)
        with open(path + ".tmp", "w", encoding="utf-8") as handle:
            handle.write(text)
        os.replace(path + ".tmp", path)
