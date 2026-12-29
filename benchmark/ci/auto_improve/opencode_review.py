"""Run the OpenCode CLI against a staged, read-only review workspace."""
from __future__ import annotations

from concurrent.futures import ThreadPoolExecutor, TimeoutError as ReviewTimeout
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile
import time

from ci.auto_improve.review import AuditBatchSchema, ISSUE_AUDIT, validated_response
from runner.process import terminate_process_tree


class _InterruptedFormat(RuntimeError):
    """The tool-free turn ended without a complete response."""


def _config(model: str, base_url: str, system: str, max_turns: int) -> dict:
    spec = {"name": model, "tool_call": True, "attachment": True,
            "modalities": {"input": ["text", "image"], "output": ["text"]},
            "limit": {"context": 128000, "output": 16384}}
    if model.lower().split("/")[-1].startswith("deepseek-"):
        spec["options"] = {"thinking": {"type": "disabled"}}
    return {
        "enabled_providers": ["review"],
        "provider": {"review": {
            "npm": "@ai-sdk/openai-compatible", "name": "review",
            "options": {"baseURL": base_url, "apiKey": "{env:REVIEW_KEY}"},
            "models": {model: spec},
        }},
        "model": f"review/{model}", "small_model": f"review/{model}",
        "agent": {"reviewer": {"mode": "primary", "steps": max_turns, "prompt": system}},
        "permission": {"*": "deny", "read": "allow", "grep": "allow", "glob": "allow",
                       "external_directory": "deny"},
        "share": "disabled", "snapshot": False, "lsp": False, "formatter": False,
    }


def _collect(proc: subprocess.Popen, prompt: str, max_turns: int, usage: dict) -> str:
    try:
        with proc.stdin:
            proc.stdin.write(prompt)
    except BrokenPipeError:
        # The CLI can exit during startup. Preserve its error event or exit status.
        pass
    final, reason = [], None
    for line in proc.stdout:
        if not line.strip():
            continue
        event = json.loads(line)
        if not isinstance(event, dict):
            raise ValueError("Invalid OpenCode event")
        kind, part = event.get("type"), event.get("part", {})
        if kind == "error":
            # Never upload raw provider errors, tool results or the session stream.
            error = event.get("error")
            data = error.get("data") if isinstance(error, dict) else None
            status = data.get("statusCode") if isinstance(data, dict) else None
            if type(status) is int and 400 <= status < 600:
                raise RuntimeError(f"OpenCode review returned HTTP {status}")
            raise RuntimeError("OpenCode reported a review error")
        if not isinstance(part, dict):
            raise ValueError("Invalid OpenCode event part")
        if kind == "step_start":
            final, reason = [], None
        elif kind == "text" and isinstance(part.get("text"), str):
            final.append(part["text"])
        elif kind == "step_finish":
            usage["num_turns"] += 1
            reason = part.get("reason")
            tokens = part.get("tokens")
            if isinstance(tokens, dict):
                for name in ("input", "output", "reasoning"):
                    if type(tokens.get(name)) is int:
                        field = name + "_tokens"
                        usage[field] = usage.get(field, 0) + tokens[name]
            if usage.get("format_retry"):
                known = ("stop", "length", "tool-calls", "content-filter", "error", "other")
                finish = reason if reason in known else "unknown"
                usage.setdefault("format_finish_reasons", []).append(finish)
                # OpenCode may continue a denied tool call itself. Count that step
                # against the same budget instead of racing it with a new process.
                if finish != "stop" and (finish not in ("length", "tool-calls") or usage["num_turns"] >= max_turns):
                    raise RuntimeError(f"OpenCode formatting failed ({finish})")
            # OpenCode's steps setting prompts the model to stop. Enforce the limit here too.
            if usage["num_turns"] > max_turns or (usage["num_turns"] == max_turns and reason != "stop"):
                raise RuntimeError("OpenCode review exhausted its turn limit")
    status = proc.wait()
    if not status and usage.get("format_retry") and reason in ("length", "tool-calls"):
        raise _InterruptedFormat(f"OpenCode formatting interrupted ({reason})")
    if status or reason != "stop" or not final:
        raise RuntimeError("OpenCode review did not finish with a complete answer")
    text = "".join(final).strip()
    fenced = re.fullmatch(r"```(?:json)?\s*(.*?)\s*```", text, re.DOTALL | re.IGNORECASE)
    return fenced[1] if fenced else text


def _embedded_verdicts(text: str, schema: dict) -> dict[str, str]:
    """Bind existing verdicts to finding IDs even in prose or a malformed envelope."""
    decoder = json.JSONDecoder()
    batch = isinstance(schema, AuditBatchSchema)
    verdicts = {}
    allowed = ISSUE_AUDIT["properties"]["verdict"]["enum"]
    start = text.find("{")
    while start >= 0:
        try:
            obj, end = decoder.raw_decode(text, start)
        except json.JSONDecodeError:
            end = start + 1
        else:
            entries = obj.get("audits") if batch and isinstance(obj.get("audits"), list) else [obj]
            for entry in entries:
                if not isinstance(entry, dict) or entry.get("verdict") not in allowed:
                    continue
                ident = entry.get("finding_id") if batch else "verdict"
                if not isinstance(ident, str) or not ident:
                    raise ValueError("OpenCode cannot associate an audit verdict with a finding")
                if batch:
                    ident = schema.resolve(entry)
                if ident in verdicts and (batch or verdicts[ident] != entry["verdict"]):
                    raise ValueError("OpenCode returned conflicting audit verdicts")
                verdicts[ident] = entry["verdict"]
        start = text.find("{", end)
    return verdicts


def ask(workspace: Path, system: str, prompt: str, schema: dict, *, model: str, key: str,
        base_url: str, max_turns: int, timeout: float) -> dict:
    executable = shutil.which(os.environ.get("AUTO_IMPROVE_OPENCODE", "opencode"))
    if not executable or not base_url:
        raise ValueError("Install the pinned OpenCode CLI and configure AUTO_IMPROVE_REVIEW_BASE_URL")
    if any(path.is_symlink() for path in workspace.rglob("*")):
        raise ValueError("OpenCode review workspace must not contain symbolic links")
    review_turns = max_turns - 2
    prompt += (f"\nComplete the review in {review_turns} turns, leaving two for format recovery. "
               "Use grep and glob early to locate the relevant "
               "implementation. Read the source before attributing a defect. Cite workspace-relative paths "
               "without line numbers in source_paths. "
               "Return one JSON object with all required fields, even for an unconfirmed finding. "
               "Use empty strings or arrays for inapplicable free-text or list fields. Schema:\n" + json.dumps(schema))
    started = time.monotonic()
    usage = {"agent": "opencode", "num_turns": 0, "total_cost_usd": None}
    # Keep config, session history and caches outside the files exposed to read/grep/glob.
    with tempfile.TemporaryDirectory(prefix="aico-opencode-") as home:
        env = {name: os.environ[name] for name in ("PATH", "LANG", "SSL_CERT_FILE", "https_proxy", "no_proxy")
               if name in os.environ}
        env.update(HOME=home, REVIEW_KEY=key,
                   OPENCODE_DISABLE_PROJECT_CONFIG="1", OPENCODE_DISABLE_CLAUDE_CODE="1",
                   OPENCODE_DISABLE_EXTERNAL_SKILLS="1", OPENCODE_DISABLE_DEFAULT_PLUGINS="1",
                   OPENCODE_DISABLE_MODELS_FETCH="1", OPENCODE_DISABLE_AUTOUPDATE="1")
        command = [executable, "run", "--pure", "--format", "json", "--agent", "reviewer",
                   "--model", f"review/{model}", "--title", "Benchmark review"]
        config = _config(model, base_url, system, review_turns)

        def run(message: str, limit: int) -> str:
            remaining = timeout - (time.monotonic() - started)
            if remaining <= 0:
                raise TimeoutError("OpenCode review timed out")
            env["OPENCODE_CONFIG_CONTENT"] = json.dumps(config)
            with ThreadPoolExecutor(max_workers=1) as worker, subprocess.Popen(
                command, cwd=workspace, env=env, text=True, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                stderr=subprocess.DEVNULL, start_new_session=True,
            ) as proc:
                try:
                    return worker.submit(_collect, proc, message, limit, usage).result(remaining)
                except BaseException as exc:
                    terminate_process_tree(proc)
                    if isinstance(exc, ReviewTimeout):
                        raise TimeoutError("OpenCode review timed out") from None
                    raise

        try:
            text = run(prompt, review_turns)
            try:
                result = json.loads(text)
                return validated_response(result, schema)
            except json.JSONDecodeError:
                problem = "The previous response was not valid JSON."
            except ValueError as exc:
                problem = str(exc)
            # A completed step can contain prose or a partial object. Reuse this
            # private session with no tools and the original deadline.
            usage["format_retry"] = True
            config["permission"] = {"*": "deny", "external_directory": "deny"}
            config["agent"]["reviewer"].pop("steps")
            config["provider"]["review"]["models"][model].setdefault("options", {})["response_format"] = {
                "type": "json_object"}
            command.append("--continue")
            original = {}
            if schema is ISSUE_AUDIT or isinstance(schema, AuditBatchSchema):
                original = _embedded_verdicts(text, schema)
                if isinstance(schema, AuditBatchSchema):
                    problem += " Keep every verdict with its original finding. Use only the supplied finding IDs."
            correction = (f"{problem} Return only the corrected JSON object for the original review. "
                          "Preserve the verdict. Include every required field and no others. "
                          "Use empty strings or arrays for inapplicable free-text or list fields. "
                          "Be concise. Tools are disabled. Use only evidence already inspected. Do not invent citations "
                          "or missing facts. This is the required JSON schema:\n" + json.dumps(schema))
            format_limit = usage["num_turns"] + 2
            try:
                text = run(correction, format_limit)
            except _InterruptedFormat:
                text = run("Start over with one compact JSON object. Do not continue the previous output "
                           "or call tools. Keep explanations brief and cite paths without excerpts. "
                           + correction, format_limit)
            try:
                corrected = json.loads(text)
            except json.JSONDecodeError:
                raise ValueError("OpenCode did not return valid JSON after formatting") from None
            corrected = validated_response(corrected, schema)
            if original and _embedded_verdicts(text, schema) != original:
                raise ValueError("OpenCode formatting changed the audit verdict")
            return corrected
        finally:
            usage["duration_ms"] = round((time.monotonic() - started) * 1000)
            (workspace / "session-usage.json").write_text(json.dumps(usage) + "\n")
