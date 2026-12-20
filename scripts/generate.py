#!/usr/bin/env python3

import os

SIMULATION_DIR = "test/simulation"


def rebase_replace(target):
    # local path replacements are relative to the go.mod that declares them
    path = target.removeprefix("=>").strip()
    if path.startswith(("./", "../")):
        return "=> " + os.path.relpath(path, SIMULATION_DIR)
    return target


def mirror_simulation_modules():
    # map module to version
    require = dict()
    replace = dict()
    mode = ""
    with open("go.mod", "r") as f:
        for line in f:
            if line.startswith("require"):
                mode = "require"
            elif line.startswith("replace"):
                mode = "replace"
            elif line in {")\n", "\n"} or line.lstrip().startswith("//"):
                pass
            elif mode == "require":
                module, version = line.strip().split(maxsplit=1)
                require[module] = version
            elif mode == "replace":
                module, version = line.strip().split(maxsplit=1)
                replace[module] = rebase_replace(version)

    # mirror to simulation go.mod
    mode = ""
    updated = ""
    with open(f"{SIMULATION_DIR}/go.mod", "r") as f:
        for line in f:
            if line.startswith("require"):
                mode = "require"
                updated += line
            elif line.startswith("replace"):
                mode = "replace"
                updated += line
            elif line in {")\n", "\n"} or line.lstrip().startswith("//"):
                updated += line
            elif mode == "require":
                module, version = line.strip().split(maxsplit=1)
                if module in require:
                    updated += f"\t{module} {require[module]}\n"
                else:
                    updated += line
            elif mode == "replace":
                module, version = line.strip().split(maxsplit=1)
                if module in replace:
                    updated += f"\t{module} {replace[module]}\n"
                else:
                    updated += line
            else:
                updated += line

    # write updated
    with open(f"{SIMULATION_DIR}/go.mod", "w") as f:
        f.write(updated)


if __name__ == "__main__":
    mirror_simulation_modules()
