"""Exercise the Windows process observer with delayed and missing snapshots."""
import json
from pathlib import Path
import shutil
import subprocess
import unittest


SHELL = shutil.which("pwsh") or shutil.which("powershell")
REPOSITORY = Path(__file__).resolve().parents[2]


@unittest.skipUnless(SHELL, "PowerShell is required to run the process observer")
class ProcessObserverTests(unittest.TestCase):
    def observe(self, sampler):
        command = """
$ErrorActionPreference = 'Stop'
""" + sampler + """
$report = & ./scripts/process-observer.ps1 -ProcessId 42 -DurationSeconds 5 | ConvertFrom-Json
@{ report = $report; processors = [Environment]::ProcessorCount } | ConvertTo-Json
"""
        result = subprocess.run([SHELL, "-NoProfile", "-NonInteractive", "-Command", command],
                                cwd=REPOSITORY, check=True, capture_output=True, text=True, timeout=30)
        return json.loads(result.stdout)

    def test_delayed_snapshot_uses_actual_interval_and_stops_on_exit(self):
        measurement = self.observe("""
$script:reads = 0
function Get-Process {
  $script:reads++
  if ($script:reads -le 2) {
    [pscustomobject]@{ TotalProcessorTime = [TimeSpan]::FromSeconds(0.5 * $script:reads)
                      StartTime = [datetime]'2026-01-01'; WorkingSet64 = 8MB }
  }
}
function Start-Sleep { param($Milliseconds) [Threading.Thread]::Sleep(750) }
""")
        report = measurement["report"]
        self.assertEqual(report["samples"], 1)
        self.assertEqual(report["requestedDurationSeconds"], 5)
        self.assertGreaterEqual(report["durationSeconds"], 0.74)
        expected = 0.5 / report["durationSeconds"] / measurement["processors"] * 100
        self.assertAlmostEqual(report["peakCpuPercent"], expected, delta=0.06)
        self.assertEqual(report["peakWorkingSetMB"], 8)

    def test_exit_before_a_sample_preserves_unknown_peaks(self):
        report = self.observe("function Get-Process { }")["report"]
        self.assertEqual(report["samples"], 0)
        self.assertEqual(report["durationSeconds"], 0)
        self.assertIsNone(report["peakCpuPercent"])
        self.assertIsNone(report["peakWorkingSetMB"])
