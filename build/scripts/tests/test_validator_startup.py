"""Exercise validator.sh and genesis.sh keyring/seed-phrase startup behavior."""

import os
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path

SCRIPTS = Path(__file__).resolve().parents[1]

MOCK_THORNODE = """#!/bin/bash
set -euo pipefail
KEYRING_DIR="$HOME/.thornode/mock-keyring"
mkdir -p "$KEYRING_DIR"

case "$1" in
  validate-seed-phrase)
    seed=$(cat)
    [ -n "$seed" ] || { echo "empty seed" >&2; exit 1; }
    exit 0
    ;;
  keys)
    shift
    # strip flags like --keyring-backend file
    args=()
    while [ $# -gt 0 ]; do
      case "$1" in
        --keyring-backend) shift 2 ;;
        --keyring-backend=*) shift ;;
        *) args+=("$1"); shift ;;
      esac
    done
    sub="${args[0]}"
    case "$sub" in
      show)
        name="${args[1]}"
        cat >/dev/null
        [ -f "$KEYRING_DIR/secp256k1-$name" ] || exit 1
        echo "thor1mockaddress"
        ;;
      add)
        name="${args[1]}"
        cat >/dev/null
        echo "keys-add:$name" >> "$HOME/events"
        touch "$KEYRING_DIR/secp256k1-$name"
        ;;
      list)
        cat >/dev/null
        ;;
      *)
        exit 1
        ;;
    esac
    ;;
  ed25519)
    name="${SIGNER_NAME:-thorchain}"
    if [ -f "$KEYRING_DIR/ed25519-$name" ]; then
      echo "thorpub1mocked25519"
      exit 0
    fi
    seed=$(cat)
    [ -n "$seed" ] || { echo "missing mnemonic for ed25519" >&2; exit 1; }
    echo "ed25519-create:$name" >> "$HOME/events"
    touch "$KEYRING_DIR/ed25519-$name"
    echo "thorpub1mocked25519"
    ;;
  init)
    echo "init" >> "$HOME/events"
    mkdir -p "$HOME/.thornode/config"
    echo '{}' > "$HOME/.thornode/config/genesis.json"
    ;;
  render-config)
    echo "render-config" >> "$HOME/events"
    mkdir -p "$HOME/.thornode/config"
    echo '{}' > "$HOME/.thornode/config/genesis.json"
    ;;
  start)
    echo "start" >> "$HOME/events"
    ;;
  *)
    exit 1
    ;;
esac
"""


class ValidatorSeedPhraseStartupTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(prefix="validator-keyring-")
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.home = self.root / "home"
        self.home.mkdir()
        self.scripts = self.root / "scripts"
        self.scripts.mkdir()
        for name in ("core.sh", "validator.sh", "genesis.sh"):
            shutil.copyfile(SCRIPTS / name, self.scripts / name)
        binary = self.scripts / "thornode"
        binary.write_text(MOCK_THORNODE)
        binary.chmod(0o755)
        self.keyring = self.home / ".thornode/mock-keyring"
        self.genesis = self.home / ".thornode/config/genesis.json"
        self.env = {
            "HOME": str(self.home),
            "PATH": str(self.scripts) + os.pathsep + os.defpath,
            "NET": "mainnet",
            "CHAIN_ID": "thorchain-1",
            "SIGNER_NAME": "thorchain",
            "SIGNER_PASSWD": "testpass",
        }

    def provision_keyring(self, secp256k1=True, ed25519=True):
        self.keyring.mkdir(parents=True, exist_ok=True)
        if secp256k1:
            (self.keyring / "secp256k1-thorchain").touch()
        if ed25519:
            (self.keyring / "ed25519-thorchain").touch()

    def run_script(self, script_name, **overrides):
        env = {**self.env, **overrides}
        return subprocess.run(
            ["bash", str(self.scripts / script_name)],
            env=env,
            text=True,
            capture_output=True,
            timeout=10,
        )

    def events(self):
        path = self.home / "events"
        return path.read_text().splitlines() if path.exists() else []

    def test_validator_fresh_boot_with_preprovisioned_keyring_needs_no_seed_file(self):
        self.provision_keyring(secp256k1=True, ed25519=True)
        res = self.run_script("validator.sh")
        self.assertEqual(res.returncode, 0, res.stdout + res.stderr)
        self.assertEqual(self.events(), ["init", "render-config", "start"])

    def test_validator_restart_with_preprovisioned_keyring_needs_no_seed_file(self):
        self.provision_keyring(secp256k1=True, ed25519=True)
        self.genesis.parent.mkdir(parents=True, exist_ok=True)
        self.genesis.write_text("{}")
        res = self.run_script("validator.sh")
        self.assertEqual(res.returncode, 0, res.stdout + res.stderr)
        self.assertEqual(self.events(), ["render-config", "start"])

    def test_validator_without_keyring_and_without_seed_file_fails_closed(self):
        res = self.run_script("validator.sh")
        self.assertNotEqual(res.returncode, 0)
        self.assertTrue("SIGNER_SEED_PHRASE_FILE" in (res.stdout + res.stderr))
        self.assertEqual(self.events(), [])

    def test_validator_missing_ed25519_key_without_seed_file_fails_closed(self):
        self.provision_keyring(secp256k1=True, ed25519=False)
        res = self.run_script("validator.sh")
        self.assertNotEqual(res.returncode, 0)
        self.assertTrue("SIGNER_SEED_PHRASE_FILE" in (res.stdout + res.stderr))
        self.assertEqual(self.events(), [])

    def test_validator_without_keyring_with_seed_file_recovers_keys_and_starts(self):
        seed_file = self.root / "seed"
        seed_file.write_text("abandon " * 23 + "art\n")
        res = self.run_script("validator.sh", SIGNER_SEED_PHRASE_FILE=str(seed_file))
        self.assertEqual(res.returncode, 0, res.stdout + res.stderr)
        self.assertEqual(
            self.events(),
            [
                "keys-add:thorchain",
                "ed25519-create:thorchain",
                "init",
                "render-config",
                "start",
            ],
        )

    def test_genesis_restart_with_preprovisioned_keyring_needs_no_seed_file(self):
        self.provision_keyring(secp256k1=True, ed25519=True)
        self.genesis.parent.mkdir(parents=True, exist_ok=True)
        self.genesis.write_text("{}")
        res = self.run_script("genesis.sh")
        self.assertEqual(res.returncode, 0, res.stdout + res.stderr)
        self.assertEqual(self.events(), ["render-config", "start"])

    def test_genesis_without_keyring_and_without_seed_file_fails_closed(self):
        res = self.run_script("genesis.sh")
        self.assertNotEqual(res.returncode, 0)
        self.assertTrue("SIGNER_SEED_PHRASE_FILE" in (res.stdout + res.stderr))
        self.assertEqual(self.events(), [])


if __name__ == "__main__":
    unittest.main()
