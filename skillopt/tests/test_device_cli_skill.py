import json
from pathlib import Path


def _task_ids(name: str) -> set[str]:
    repo_root = Path(__file__).resolve().parents[2]
    path = repo_root / "skillopt" / "suites" / "device-cli" / name
    return {task["id"] for task in json.loads(path.read_text(encoding="utf-8"))["tasks"]}


def test_device_cli_skill_passes_lint():
    from skillopt.skill_lint import lint_skill_text

    path = Path(__file__).resolve().parents[2] / "src" / "agent" / "config" / "skills" / "device-cli" / "SKILL.md"
    assert lint_skill_text(path.read_text(encoding="utf-8")) == []


def test_crossapp_suites_are_separate_from_device_cli_suites():
    device = _task_ids("device_cli_train.json") | _task_ids("device_cli_verification.json")
    crossapp = _task_ids("crossapp_train.json") | _task_ids("crossapp_verification.json")
    assert device and crossapp and device.isdisjoint(crossapp)
