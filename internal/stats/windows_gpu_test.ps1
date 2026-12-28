# Windows PowerShell 5.1 fixture for hosted runners without hardware GPUs.
$ErrorActionPreference = 'Stop'
function Get-CimInstance($ClassName) {
    switch ($ClassName) {
        'Win32_PerfRawData_GPUPerformanceCounters_GPUAdapterMemory' {
            @{ Name = 'luid_0x00000000_0x000000ab_phys_0'; DedicatedUsage = 0; SharedUsage = 8589934592 }
        }
        'Win32_PerfRawData_GPUPerformanceCounters_GPUEngine' {
            foreach ($i in 1..10000) {
                @{ Name = "pid_${i}_luid_0x00000000_0x000000ab_phys_0_eng_0_engtype_3D";
                   RunningTime = $i; Timestamp_Sys100NS = 132000000000000000 }
            }
        }
        default { throw "Unexpected class: $ClassName" }
    }
}

$output = [IO.StringWriter]::new()
$stdin = [Console]::In
$stdout = [Console]::Out
try {
    [Console]::SetIn([IO.StringReader]::new('sample'))
    [Console]::SetOut($output)
    & "$PSScriptRoot/windows_gpu.ps1"
} finally {
    [Console]::SetIn($stdin)
    [Console]::SetOut($stdout)
}

$count = 0
foreach ($line in $output.ToString().Trim() -split '\r?\n') {
    if ([Text.Encoding]::UTF8.GetByteCount($line) -ge 1MB) { throw 'Oversized scanner record' }
    $part = $line | ConvertFrom-Json
    foreach ($engine in $part.Engines) {
        $count++
        if ($engine.Running -ne $count -or $engine.Timestamp -ne 132000000000000000 -or
            $engine.Name -ne "pid_${count}_luid_0x00000000_0x000000ab_phys_0_eng_0_engtype_3D") {
            throw 'Invalid engine counters'
        }
    }
}
if ($count -ne 10000 -or $part.Adapters -isnot [array] -or $part.Memory[0].Dedicated -ne 0 -or
    $part.Memory[0].Shared -ne 8589934592 -or $part.Memory[0].Name -ne 'luid_0x00000000_0x000000ab_phys_0') {
    throw 'Incomplete sample'
}
