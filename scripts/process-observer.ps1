param(
  [Parameter(Mandatory = $true)][int]$ProcessId,
  [int]$DurationSeconds = 30,
  [string]$Output = ""
)

$logicalProcessors = [Environment]::ProcessorCount
$initial = Get-Process -Id $ProcessId -ErrorAction SilentlyContinue
$previousCPU = $initial.TotalProcessorTime.TotalSeconds
$startTime = $initial.StartTime
$clock = [Diagnostics.Stopwatch]::StartNew()
$previousAt = 0.0
$peakMemory = $null
$peakCPU = $null
$samples = 0
while ($null -ne $previousCPU -and $clock.Elapsed.TotalSeconds -lt $DurationSeconds) {
  $remainingMS = ($DurationSeconds - $clock.Elapsed.TotalSeconds) * 1000
  Start-Sleep -Milliseconds ([Math]::Max(1, [Math]::Min(500, [Math]::Ceiling($remainingMS))))
  $process = Get-Process -Id $ProcessId -ErrorAction SilentlyContinue
  if (-not $process -or $process.StartTime -ne $startTime) { break }
  $currentCPU = $process.TotalProcessorTime.TotalSeconds
  $workingSet = $process.WorkingSet64
  $currentAt = $clock.Elapsed.TotalSeconds
  if ($null -eq $currentCPU -or $currentCPU -lt $previousCPU) { break }
  $cpu = ($currentCPU - $previousCPU) / ($currentAt - $previousAt) / $logicalProcessors * 100
  $previousCPU = $currentCPU
  $previousAt = $currentAt
  $peakCPU = [Math]::Max([double]$peakCPU, $cpu)
  $peakMemory = [Math]::Max([long]$peakMemory, $workingSet)
  $samples++
}
$peakMemoryMB = $null
if ($samples -gt 0) {
  $peakCPU = [Math]::Round($peakCPU, 2)
  $peakMemoryMB = [Math]::Round($peakMemory / 1MB, 2)
}
$report = [pscustomobject]@{
  samples = $samples
  requestedDurationSeconds = $DurationSeconds
  durationSeconds = [Math]::Round($previousAt, 3)
  peakCpuPercent = $peakCPU
  peakWorkingSetMB = $peakMemoryMB
}
$json = $report | ConvertTo-Json
if ($Output) { Set-Content -LiteralPath $Output -Value $json -Encoding UTF8 }
$json
