#!/usr/bin/env python3
"""Exercise the Linux installer without writing real systemd files or requiring root.

Pass a built Linux gpufleet-server binary. The actual executable is started twice
from its generated unit's WorkingDirectory, after removing the archive contents.
"""
import os
from pathlib import Path
import shutil
import socket
import subprocess
import sys
import tempfile
import time
import urllib.request

ROOT = Path(__file__).resolve().parents[1]
INSTALLER = ROOT / "scripts/install-server-linux.sh"


def executable(path, body):
    path.write_text("#!/bin/sh\n" + body + "\n")
    path.chmod(0o755)


def assert_dashboard(binary, unit, expected_index):
    settings = dict(line.split("=", 1) for line in unit.splitlines() if "=" in line)
    cwd = Path(settings["WorkingDirectory"])
    env_file = Path(settings["EnvironmentFile"])
    env = dict(line.split("=", 1) for line in env_file.read_text().splitlines())
    with socket.socket() as reserved:
        reserved.bind(("127.0.0.1", 0))
        port = reserved.getsockname()[1]
    env["GPUFLEET_ADDR"] = f"127.0.0.1:{port}"
    env["GPUFLEET_DISABLE_TELEMETRY"] = "true"
    process = subprocess.Popen([str(binary)], cwd=cwd, env={**os.environ, **env},
                               stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
    try:
        for _ in range(100):
            if process.poll() is not None:
                raise AssertionError("server exited: " + process.stdout.read().decode(errors="replace"))
            try:
                with urllib.request.urlopen(f"http://127.0.0.1:{port}/", timeout=1) as response:
                    assert response.status == 200
                    assert response.read() == expected_index
                break
            except OSError:
                time.sleep(0.1)
        else:
            raise AssertionError("dashboard did not become available")
    finally:
        process.terminate()
        try:
            process.wait(timeout=5)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait(timeout=5)
        process.stdout.close()


def install(package, target, mock, log, web=None):
    target.mkdir(exist_ok=True)
    env = {
        **os.environ,
        "PATH": f"{mock}:{os.environ['PATH']}",
        "SYSTEMCTL_LOG": str(log),
        "REPO_DIR": str(package),
        "INSTALL_DIR": str(target),
        "BIN_PATH": str(target / "custom-server"),
        "DATA_DIR": str(target / "data"),
        "ENV_DIR": str(target / "env"),
        "UNIT_FILE": str(target / "test.service"),
        "SERVICE_NAME": "gpufleet-install-test",
        "ADDR": "127.0.0.1:9008",
        "MIN_FREE_MB": "0",
    }
    env.pop("PREBUILT_BIN", None)
    env.pop("WEB_DIR", None)
    env.pop("ENV_FILE", None)
    if web is not None:
        env["WEB_DIR"] = str(web)
    subprocess.run(["sh", str(INSTALLER)], cwd=package, env=env, check=True)
    return (target / "test.service").read_text(), (target / "env/server.env").read_text()


def main(binary):
    binary = Path(binary).resolve(strict=True)
    with tempfile.TemporaryDirectory(prefix="gpufleet-install-") as tmp:
        base = Path(tmp)
        mocks = base / "mocks"
        mocks.mkdir()
        executable(mocks / "id", 'if [ "$1" = -u ]; then echo 0; else exec /usr/bin/id "$@"; fi')
        executable(mocks / "systemctl", 'printf "%s\\n" "$*" >> "$SYSTEMCTL_LOG"')
        log = base / "systemctl.log"
        target = base / "installed"
        expected_index = (ROOT / "web/dist/index.html").read_bytes()
        for iteration in range(2):
            archive = base / "archive"
            (archive / "bin").mkdir(parents=True)
            shutil.copy2(binary, archive / "bin/gpufleet-server")
            dashboard = archive / "custom-web" if iteration else archive / "web/dist"
            shutil.copytree(ROOT / "web/dist", dashboard)
            (archive / "CHANGELOG.md").write_text(f"release {iteration}")
            (archive / "scripts").mkdir()
            shutil.copy2(ROOT / "scripts/backup-server-linux.sh", archive / "scripts")
            unit, env = install(archive, target, mocks, log, dashboard if iteration else None)
            installed_release = target / "release"
            assert f"WorkingDirectory={installed_release}\n" in unit
            assert f"GPUFLEET_REPO_DIR={installed_release}\n" in env
            assert f"GPUFLEET_WEB_DIR={installed_release / 'web/dist'}\n" in env
            assert str(archive) not in unit and str(archive) not in env
            assert "ProtectHome=true\n" in unit and "PrivateTmp=true\n" in unit
            assert (installed_release / "CHANGELOG.md").read_text() == f"release {iteration}"
            assert (installed_release / "scripts/backup-server-linux.sh").is_file()
            assert (target / "env/server.env").stat().st_mode & 0o777 == 0o600
            if iteration == 0:
                (target / "data/retain-me").write_text("keep")
            shutil.rmtree(archive)
            assert_dashboard(target / "custom-server", unit, expected_index)
            assert_dashboard(target / "custom-server", unit, expected_index)
            assert (target / "data/retain-me").read_text() == "keep"
            print(f"PASS: archive removal, real dashboard HTTP 200, restart, install {iteration + 1}")

        # A prebuilt binary in an actual source-layout checkout must preserve
        # the checkout used by the Git-based update implementation.
        source = base / "source-checkout"
        (source / "bin").mkdir(parents=True)
        shutil.copy2(binary, source / "bin/gpufleet-server")
        (source / "cmd/gpufleet-server").mkdir(parents=True)
        (source / "go.mod").write_text("module gpufleet\n")
        shutil.copytree(ROOT / "web/dist", source / "web/dist")
        unit, env = install(source, base / "source-installed", mocks, log)
        assert f"WorkingDirectory={source}\n" in unit
        assert f"GPUFLEET_REPO_DIR={source}\n" in env
        assert f"GPUFLEET_WEB_DIR={source / 'web/dist'}\n" in env
        assert not (base / "source-installed/release").exists()
        print("PASS: source-layout prebuilt retains Git update paths")
        commands = log.read_text().splitlines()
        assert commands.count("enable gpufleet-install-test") == 3
        assert commands.count("restart gpufleet-install-test") == 3
        print("PASS: enable/restart commands issued on every install")


if __name__ == "__main__":
    main(sys.argv[1])
