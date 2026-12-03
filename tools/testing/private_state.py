"""Durable, private state shared by the isolated environment and live acceptance."""
import json
import os
from pathlib import Path
import tempfile


def private_json(path, value):
    write_private(path, json.dumps(value, indent=2) + "\n")


def write_private(path, value):
    temporary = None
    try:
        with tempfile.NamedTemporaryFile(mode="w", encoding="utf-8", prefix="." + path.name + ".",
                                         dir=path.parent, delete=False) as output:
            temporary = Path(output.name)
            temporary.chmod(0o600)
            output.write(value)
            output.flush()
            os.fsync(output.fileno())
        if os.name == "nt":
            import ctypes
            from ctypes import wintypes
            move = ctypes.WinDLL("kernel32", use_last_error=True).MoveFileExW
            move.argtypes = (wintypes.LPCWSTR, wintypes.LPCWSTR, wintypes.DWORD)
            move.restype = wintypes.BOOL
            if not move(str(temporary), str(path), 0x1 | 0x8):  # REPLACE_EXISTING | WRITE_THROUGH
                raise ctypes.WinError(ctypes.get_last_error())
        else:
            os.replace(temporary, path)
            directory = os.open(path.parent, os.O_RDONLY | os.O_DIRECTORY)
            try:
                os.fsync(directory)
            finally:
                os.close(directory)
    finally:
        if temporary is not None:
            temporary.unlink(missing_ok=True)
