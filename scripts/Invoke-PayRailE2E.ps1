[CmdletBinding()]
param(
    [int]$BenchmarkWarmupSeconds = 3,
    [int]$BenchmarkDurationSeconds = 10,
    [int]$BenchmarkRepetitions = 3,
    [int[]]$BenchmarkConcurrency = @(1, 5, 10),
    [switch]$SkipUnitTests,
    [switch]$SkipBenchmarks,
    [switch]$DropTestDatabases,
    [switch]$StopPostgresWhenDone
)

Set-StrictMode -Version 2.0
$ErrorActionPreference = 'Stop'

# PayRail end-to-end runner for Windows PowerShell 5.1 / PowerShell 7.
# Version 2.0: Independent PostgreSQL migration budget, warm-up, repeated benchmark runs and median summaries.
# It creates uniquely named disposable databases and never drops the Compose volume.

$script:ProjectRoot = (Resolve-Path (Join-Path $PSScriptRoot '..')).Path
$script:RunStamp = Get-Date -Format 'yyyyMMdd-HHmmss-fff'
$script:ArtifactRoot = Join-Path $script:ProjectRoot 'test-results'
$script:ResultDir = Join-Path $script:ArtifactRoot ("run-{0}" -f $script:RunStamp)
$script:BinDir = Join-Path $script:ProjectRoot '.payrail-e2e-bin'
$script:Checks = New-Object 'System.Collections.ArrayList'
$script:BenchmarkSummaries = New-Object 'System.Collections.ArrayList'
$script:State = @{}
$script:StartedProcesses = New-Object 'System.Collections.ArrayList'
$script:HttpClient = $null
$script:ApiBase = $null
$script:ApiPort = $null
$script:GoodReceiverPort = $null
$script:BadReceiverPort = $null
$script:DatabaseName = $null
$script:IntegrationDatabaseName = $null
$script:DatabaseURL = $null
$script:ApiProcess = $null
$script:GoodReceiverProcess = $null
$script:BadReceiverProcess = $null
$script:ApiEnvironment = @{}
$script:FatalError = $null
$script:GoVersion = $null
$script:DockerVersion = $null
$script:RaceToolchainSummary = 'not collected'

New-Item -ItemType Directory -Force -Path $script:ResultDir, $script:BinDir | Out-Null
$script:LogPath = Join-Path $script:ResultDir 'runner.log'
$script:TranscriptPath = Join-Path $script:ResultDir 'api-transcript.jsonl'

function Write-RunLog {
    param([string]$Message)
    $line = '[{0}] {1}' -f (Get-Date).ToString('o'), $Message
    Write-Host $line
    Add-Content -LiteralPath $script:LogPath -Value $line -Encoding UTF8
}

function Add-Check {
    param(
        [string]$Name,
        [ValidateSet('PASS', 'FAIL', 'SKIP', 'INFO')][string]$Status,
        [string]$Details = ''
    )
    [void]$script:Checks.Add([pscustomobject]@{
        name = $Name
        status = $Status
        details = $Details
        timestamp = (Get-Date).ToUniversalTime().ToString('o')
    })
    Write-RunLog ("[{0}] {1}{2}" -f $Status, $Name, $(if ($Details) { " - $Details" } else { '' }))
}

function Assert-True {
    param([bool]$Condition, [string]$Message)
    if (-not $Condition) { throw $Message }
}

function Assert-Equal {
    param($Actual, $Expected, [string]$Message)
    if ($null -eq $Actual -and $null -eq $Expected) { return }
    if ($null -eq $Actual -or $null -eq $Expected -or [string]$Actual -ne [string]$Expected) {
        throw ("{0}. Expected <{1}>, got <{2}>." -f $Message, $Expected, $Actual)
    }
}

function Invoke-Stage {
    param([string]$Name, [scriptblock]$Action)
    Write-RunLog "START: $Name"
    try {
        & $Action
        Add-Check -Name $Name -Status PASS
        return $true
    }
    catch {
        Add-Check -Name $Name -Status FAIL -Details $_.Exception.Message
        Write-RunLog ("ERROR in {0}: {1}" -f $Name, ($_ | Out-String).Trim())
        return $false
    }
}


function ConvertTo-WindowsQuotedArgument {
    param([AllowNull()][string]$Argument)

    if ($null -eq $Argument) { $Argument = '' }
    if ($Argument.Length -gt 0 -and $Argument -notmatch '[\s"]') {
        return $Argument
    }

    # Quote according to the Windows C-runtime command-line parsing rules.
    # Backslashes immediately before quotes, and at the end of a quoted
    # argument, need to be doubled.
    $builder = New-Object System.Text.StringBuilder
    [void]$builder.Append([char]34)
    $backslashCount = 0

    for ($i = 0; $i -lt $Argument.Length; $i++) {
        $character = $Argument[$i]
        if ($character -eq [char]92) {
            $backslashCount++
            continue
        }

        if ($character -eq [char]34) {
            for ($j = 0; $j -lt (2 * $backslashCount + 1); $j++) {
                [void]$builder.Append([char]92)
            }
            [void]$builder.Append([char]34)
            $backslashCount = 0
            continue
        }

        for ($j = 0; $j -lt $backslashCount; $j++) {
            [void]$builder.Append([char]92)
        }
        $backslashCount = 0
        [void]$builder.Append($character)
    }

    for ($j = 0; $j -lt (2 * $backslashCount); $j++) {
        [void]$builder.Append([char]92)
    }
    [void]$builder.Append([char]34)
    return $builder.ToString()
}

function ConvertTo-WindowsCommandLine {
    param([string[]]$Arguments)

    $parts = @()
    foreach ($argument in $Arguments) {
        $parts += (ConvertTo-WindowsQuotedArgument -Argument ([string]$argument))
    }
    return [string]::Join(' ', [string[]]$parts)
}

function Invoke-NativeProcess {
    param(
        [string]$Executable,
        [string[]]$Arguments,
        [hashtable]$Environment = @{}
    )

    # Use System.Diagnostics.Process instead of PowerShell's native-command
    # pipeline. In Windows PowerShell 5.1, native stderr can become a
    # NativeCommandError record and terminate a script using ErrorAction Stop,
    # even when Docker exits successfully.
    $startInfo = New-Object System.Diagnostics.ProcessStartInfo
    $startInfo.FileName = $Executable
    $startInfo.WorkingDirectory = $script:ProjectRoot
    $startInfo.Arguments = ConvertTo-WindowsCommandLine -Arguments $Arguments
    $startInfo.UseShellExecute = $false
    $startInfo.CreateNoWindow = $true
    $startInfo.RedirectStandardOutput = $true
    $startInfo.RedirectStandardError = $true

    foreach ($key in $Environment.Keys) {
        if ($null -eq $Environment[$key]) {
            [void]$startInfo.EnvironmentVariables.Remove([string]$key)
        }
        else {
            $startInfo.EnvironmentVariables[[string]$key] = [string]$Environment[$key]
        }
    }

    $process = New-Object System.Diagnostics.Process
    $process.StartInfo = $startInfo
    try {
        if (-not $process.Start()) {
            throw "Could not start native process: $Executable"
        }

        # Drain both streams asynchronously to avoid pipe-buffer deadlocks.
        $stdoutTask = $process.StandardOutput.ReadToEndAsync()
        $stderrTask = $process.StandardError.ReadToEndAsync()
        $process.WaitForExit()
        $stdoutText = $stdoutTask.GetAwaiter().GetResult()
        $stderrText = $stderrTask.GetAwaiter().GetResult()

        return [pscustomobject]@{
            ExitCode = [int]$process.ExitCode
            StdOut = [string]$stdoutText
            StdErr = [string]$stderrText
        }
    }
    finally {
        $process.Dispose()
    }
}

function Invoke-RaceToolchainProbe {
    param([string]$CompilerExecutable, [string[]]$CompilerExtraArguments = @())

    $probeDir = Join-Path $script:ResultDir 'race-toolchain-probe'
    New-Item -ItemType Directory -Force -Path $probeDir | Out-Null

    # First test the configured C compiler independently of Go/cgo.
    $cSourcePath = Join-Path $probeDir 'compiler-probe.c'
    $cExecutablePath = Join-Path $probeDir 'compiler-probe.exe'
    $cSource = @'
#include <stdio.h>
int main(void) {
    puts("payrail_c_compiler_probe=ok");
    return 0;
}
'@
    $probeEncoding = [System.Text.UTF8Encoding]::new($false)
    [System.IO.File]::WriteAllText($cSourcePath, $cSource, $probeEncoding)

    $cCompilerOK = $false
    $cCompileResult = $null
    $cRunResult = $null
    if ($CompilerExecutable) {
        $cArguments = @()
        $cArguments += $CompilerExtraArguments
        $cArguments += @('-Wall', '-Werror', $cSourcePath, '-o', $cExecutablePath)
        $cCompileResult = Invoke-NativeProcess -Executable $CompilerExecutable -Arguments $cArguments
        [System.IO.File]::WriteAllText((Join-Path $probeDir 'compiler-probe-build.stdout'), $cCompileResult.StdOut, [System.Text.Encoding]::UTF8)
        [System.IO.File]::WriteAllText((Join-Path $probeDir 'compiler-probe-build.stderr'), $cCompileResult.StdErr, [System.Text.Encoding]::UTF8)
        if ($cCompileResult.ExitCode -eq 0 -and (Test-Path -LiteralPath $cExecutablePath)) {
            $cRunResult = Invoke-NativeProcess -Executable $cExecutablePath -Arguments @()
            [System.IO.File]::WriteAllText((Join-Path $probeDir 'compiler-probe-run.stdout'), $cRunResult.StdOut, [System.Text.Encoding]::UTF8)
            [System.IO.File]::WriteAllText((Join-Path $probeDir 'compiler-probe-run.stderr'), $cRunResult.StdErr, [System.Text.Encoding]::UTF8)
            $cCompilerOK = ($cRunResult.ExitCode -eq 0 -and $cRunResult.StdOut -match 'payrail_c_compiler_probe=ok')
        }
    }
    else {
        [System.IO.File]::WriteAllText((Join-Path $probeDir 'compiler-probe-build.stderr'), 'Configured C compiler could not be resolved from go env CC.', [System.Text.Encoding]::UTF8)
    }

    # Run a tiny Go program that explicitly imports C both normally and with
    # -race. Comparing the two isolates cgo failures from race-runtime failures.
    $goProbePath = Join-Path $probeDir 'cgo-race-probe.go'
    $goProbeSource = @'
package main

/*
static int payrail_cgo_race_probe_value(void) { return 42; }
*/
import "C"
import "fmt"

func main() {
    fmt.Printf("payrail_cgo_race_probe=%d\n", int(C.payrail_cgo_race_probe_value()))
}
'@
    [System.IO.File]::WriteAllText($goProbePath, $goProbeSource, $probeEncoding)
    $goCgoResult = Invoke-NativeProcess -Executable 'go' -Arguments @('run', $goProbePath)
    [System.IO.File]::WriteAllText((Join-Path $probeDir 'cgo-probe.stdout'), $goCgoResult.StdOut, [System.Text.Encoding]::UTF8)
    [System.IO.File]::WriteAllText((Join-Path $probeDir 'cgo-probe.stderr'), $goCgoResult.StdErr, [System.Text.Encoding]::UTF8)
    $goCgoOK = ($goCgoResult.ExitCode -eq 0 -and $goCgoResult.StdOut -match 'payrail_cgo_race_probe=42')

    $goRaceResult = Invoke-NativeProcess -Executable 'go' -Arguments @('run', '-race', $goProbePath)
    [System.IO.File]::WriteAllText((Join-Path $probeDir 'cgo-race-probe.stdout'), $goRaceResult.StdOut, [System.Text.Encoding]::UTF8)
    [System.IO.File]::WriteAllText((Join-Path $probeDir 'cgo-race-probe.stderr'), $goRaceResult.StdErr, [System.Text.Encoding]::UTF8)
    $goRaceOK = ($goRaceResult.ExitCode -eq 0 -and $goRaceResult.StdOut -match 'payrail_cgo_race_probe=42')

    $cStatus = if ($cCompilerOK) { 'PASS' } else { 'FAIL' }
    $goCgoStatus = if ($goCgoOK) { 'PASS' } else { 'FAIL' }
    $goRaceStatus = if ($goRaceOK) { 'PASS' } else { 'FAIL' }
    $details = "C compiler=$cStatus; standalone Go cgo=$goCgoStatus; standalone Go cgo/race=$goRaceStatus. Details: race-toolchain-probe/."
    Add-Check -Name 'Race toolchain preflight' -Status INFO -Details $details
    return [pscustomobject]@{
        CCompilerOK = $cCompilerOK
        CgoOK = $goCgoOK
        CgoRaceOK = $goRaceOK
        CCompilerStatus = $cStatus
        CgoStatus = $goCgoStatus
        CgoRaceStatus = $goRaceStatus
    }
}

function Invoke-NativeCommand {
    param(
        [string]$Name,
        [string]$Executable,
        [string[]]$Arguments,
        [string]$OutputFile,
        [hashtable]$Environment = @{},
        [switch]$AllowFailure
    )

    Write-RunLog ("COMMAND: {0} {1}" -f $Executable, ($Arguments -join ' '))

    $stderrFile = "$OutputFile.stderr"
    $result = Invoke-NativeProcess -Executable $Executable -Arguments $Arguments -Environment $Environment
    [System.IO.File]::WriteAllText($OutputFile, $result.StdOut, [System.Text.Encoding]::UTF8)
    [System.IO.File]::WriteAllText($stderrFile, $result.StdErr, [System.Text.Encoding]::UTF8)

    if (-not [string]::IsNullOrWhiteSpace($result.StdErr)) {
        Write-RunLog ("{0} wrote diagnostic output to {1}. Exit code: {2}." -f `
            $Name, (Split-Path $stderrFile -Leaf), $result.ExitCode)
    }

    if ($result.ExitCode -ne 0) {
        Add-Check -Name $Name -Status FAIL -Details ("exit code {0}; see {1} and {2}" -f `
            $result.ExitCode, (Split-Path $OutputFile -Leaf), (Split-Path $stderrFile -Leaf))

        if (-not $AllowFailure) {
            throw "$Name failed with exit code $($result.ExitCode). See $OutputFile and $stderrFile"
        }
        return $false
    }

    Add-Check -Name $Name -Status PASS
    return $true
}

function Start-LoggedProcess {
    param(
        [string]$Name,
        [string]$Executable,
        [hashtable]$Environment,
        [string]$StdoutPath,
        [string]$StderrPath
    )
    $oldEnvironment = @{}
    foreach ($key in $Environment.Keys) {
        $oldEnvironment[$key] = [Environment]::GetEnvironmentVariable($key, 'Process')
        [Environment]::SetEnvironmentVariable($key, [string]$Environment[$key], 'Process')
    }
    try {
        $process = Start-Process -FilePath $Executable -WorkingDirectory $script:ProjectRoot `
            -RedirectStandardOutput $StdoutPath -RedirectStandardError $StderrPath `
            -PassThru -WindowStyle Hidden
    }
    finally {
        foreach ($key in $Environment.Keys) {
            [Environment]::SetEnvironmentVariable($key, $oldEnvironment[$key], 'Process')
        }
    }
    [void]$script:StartedProcesses.Add($process)
    Write-RunLog ("Started {0} (PID {1}); logs: {2}, {3}" -f $Name, $process.Id, $StdoutPath, $StderrPath)
    return $process
}

function Stop-LoggedProcess {
    param($Process, [string]$Name)
    if ($null -ne $Process) {
        try {
            if (-not $Process.HasExited) {
                $Process.Kill()
                [void]$Process.WaitForExit(10000)
                Write-RunLog "Stopped $Name (PID $($Process.Id))."
            }
        }
        catch {
            Write-RunLog "Could not stop $Name cleanly: $($_.Exception.Message)"
        }
    }
}

function Get-FreeTcpPort {
    $listener = [System.Net.Sockets.TcpListener]::new([System.Net.IPAddress]::Loopback, 0)
    $listener.Start()
    $port = ([System.Net.IPEndPoint]$listener.LocalEndpoint).Port
    $listener.Stop()
    return $port
}

function Test-TcpPort {
    param([int]$Port)
    $client = [System.Net.Sockets.TcpClient]::new()
    try {
        $task = $client.ConnectAsync('127.0.0.1', $Port)
        if (-not $task.Wait(300)) { return $false }
        return $client.Connected
    }
    catch { return $false }
    finally { $client.Close() }
}

function Wait-TcpPort {
    param([int]$Port, [int]$TimeoutSeconds = 20, [string]$ProcessName = 'process')
    $deadline = (Get-Date).AddSeconds($TimeoutSeconds)
    while ((Get-Date) -lt $deadline) {
        if (Test-TcpPort -Port $Port) { return }
        Start-Sleep -Milliseconds 250
    }
    throw "$ProcessName did not listen on 127.0.0.1:$Port within $TimeoutSeconds seconds."
}

function Initialize-HttpClient {
    Add-Type -AssemblyName System.Net.Http
    $script:HttpClient = [System.Net.Http.HttpClient]::new()
    $script:HttpClient.Timeout = [TimeSpan]::FromSeconds(15)
}

function Invoke-HttpRequest {
    param(
        [string]$Method,
        [string]$Uri,
        [AllowNull()]
        [AllowEmptyString()]
        [string]$Body = $null,
        [string]$IdempotencyKey = $null
    )
    $request = [System.Net.Http.HttpRequestMessage]::new(
        [System.Net.Http.HttpMethod]::new($Method), $Uri
    )
    $response = $null
    # Windows PowerShell may bind an omitted [string] argument as an empty
    # string rather than $null. Never attach empty content to GET/HEAD requests.
    if (-not [string]::IsNullOrEmpty($Body)) {
        if ($Method -eq 'GET' -or $Method -eq 'HEAD') {
            throw "HTTP $Method requests must not include a request body."
        }
        $request.Content = [System.Net.Http.StringContent]::new(
            $Body, [System.Text.Encoding]::UTF8, 'application/json'
        )
    }
    if (-not [string]::IsNullOrWhiteSpace($IdempotencyKey)) {
        [void]$request.Headers.TryAddWithoutValidation('Idempotency-Key', $IdempotencyKey)
    }
    try {
        $response = $script:HttpClient.SendAsync($request).GetAwaiter().GetResult()
        $responseBody = $response.Content.ReadAsStringAsync().GetAwaiter().GetResult()
        $headers = @{}
        foreach ($header in $response.Headers) { $headers[$header.Key] = ($header.Value -join ',') }
        foreach ($header in $response.Content.Headers) { $headers[$header.Key] = ($header.Value -join ',') }
        $parsed = $null
        if (-not [string]::IsNullOrWhiteSpace($responseBody)) {
            try { $parsed = ConvertFrom-Json -InputObject $responseBody } catch { }
        }
        return [pscustomobject]@{
            StatusCode = [int]$response.StatusCode
            Body = $responseBody
            Json = $parsed
            Headers = $headers
        }
    }
    catch {
        # Record transport failures too. Previously, failed SendAsync calls left
        # no transcript entry, making startup failures difficult to distinguish.
        try {
            $failureRecord = [ordered]@{
                timestamp = (Get-Date).ToUniversalTime().ToString('o')
                method = $Method
                uri = $Uri
                transport_error = ($_ | Out-String).Trim()
            }
            Add-Content -LiteralPath $script:TranscriptPath `
                -Value ($failureRecord | ConvertTo-Json -Depth 10 -Compress) -Encoding UTF8
        }
        catch {
            Write-RunLog "Could not record HTTP transport failure: $($_.Exception.Message)"
        }
        throw
    }
    finally {
        if ($null -ne $response) { $response.Dispose() }
        $request.Dispose()
    }
}

function Invoke-Api {
    param(
        [string]$Method,
        [string]$Path,
        [string]$Body = $null,
        [string]$Key = $null,
        [int[]]$ExpectedStatus = @(200)
    )
    $result = Invoke-HttpRequest -Method $Method -Uri ($script:ApiBase + $Path) -Body $Body -IdempotencyKey $Key
    $safeBody = $result.Body
    $safeBody = [regex]::Replace($safeBody, '"signing_secret"\s*:\s*"[^"]*"', '"signing_secret":"[REDACTED]"')
    $record = [ordered]@{
        timestamp = (Get-Date).ToUniversalTime().ToString('o')
        method = $Method
        path = $Path
        idempotency_key = $Key
        request_body = $Body
        status_code = $result.StatusCode
        response_headers = $result.Headers
        response_body = $safeBody
    }
    Add-Content -LiteralPath $script:TranscriptPath -Value ($record | ConvertTo-Json -Depth 20 -Compress) -Encoding UTF8
    if ($ExpectedStatus -notcontains $result.StatusCode) {
        throw ("{0} {1} returned HTTP {2}; expected {3}. Body: {4}" -f $Method, $Path, $result.StatusCode, ($ExpectedStatus -join ','), $safeBody)
    }
    return $result
}

function Wait-PaymentStatus {
    param([string]$ID, [string]$Expected = 'succeeded', [int]$TimeoutSeconds = 30)
    $deadline = (Get-Date).AddSeconds($TimeoutSeconds)
    do {
        $result = Invoke-Api -Method GET -Path "/v1/payment_intents/$ID" -ExpectedStatus @(200)
        if ($result.Json.status -eq $Expected) { return $result.Json }
        Start-Sleep -Milliseconds 400
    } while ((Get-Date) -lt $deadline)
    throw "PaymentIntent $ID did not reach '$Expected'; last status was '$($result.Json.status)'."
}

function Wait-RefundStatus {
    param([string]$ID, [string]$Expected = 'succeeded', [int]$TimeoutSeconds = 30)
    $deadline = (Get-Date).AddSeconds($TimeoutSeconds)
    do {
        $result = Invoke-Api -Method GET -Path "/v1/refunds/$ID" -ExpectedStatus @(200)
        if ($result.Json.status -eq $Expected) { return $result.Json }
        Start-Sleep -Milliseconds 400
    } while ((Get-Date) -lt $deadline)
    throw "Refund $ID did not reach '$Expected'; last status was '$($result.Json.status)'."
}

function New-PaymentMethod {
    param([string]$Customer, [string]$Scenario, [string]$Key)
    $body = @{ customer_id = $Customer; type = 'card'; test_scenario = $Scenario } | ConvertTo-Json -Compress
    $response = Invoke-Api -Method POST -Path '/v1/payment_methods' -Body $body -Key $Key -ExpectedStatus @(201)
    return $response.Json
}

function New-PaymentIntent {
    param(
        [string]$Customer,
        [int64]$Amount,
        [string]$CaptureMethod = 'automatic',
        [string]$ConfirmationMethod = 'automatic',
        [string]$Key
    )
    $body = @{
        amount = $Amount
        currency = 'INR'
        customer_id = $Customer
        capture_method = $CaptureMethod
        confirmation_method = $ConfirmationMethod
    } | ConvertTo-Json -Compress
    $response = Invoke-Api -Method POST -Path '/v1/payment_intents' -Body $body -Key $Key -ExpectedStatus @(201)
    return $response.Json
}

function Start-PayRailProcess {
    param([string]$LogSuffix)
    $stdoutPath = Join-Path $script:ResultDir "payrail-$LogSuffix.stdout.log"
    $stderrPath = Join-Path $script:ResultDir "payrail-$LogSuffix.stderr.log"
    $script:ApiProcess = Start-LoggedProcess -Name 'PayRail API' `
        -Executable (Join-Path $script:BinDir 'payrail.exe') `
        -Environment $script:ApiEnvironment `
        -StdoutPath $stdoutPath `
        -StderrPath $stderrPath

    Write-RunLog ("Waiting for PayRail PID {0} on TCP port {1}, then /healthz." -f `
        $script:ApiProcess.Id, $script:ApiPort)

    $deadline = (Get-Date).AddSeconds(90)
    $lastTcpListening = $false
    $lastHealthError = 'No HTTP health probe has completed yet.'

    while ((Get-Date) -lt $deadline) {
        if ($script:ApiProcess.HasExited) {
            $exitCode = $script:ApiProcess.ExitCode
            $stdoutTail = if (Test-Path -LiteralPath $stdoutPath) {
                (Get-Content -LiteralPath $stdoutPath -Tail 20 | Out-String).Trim()
            } else { '[stdout log missing]' }
            $stderrTail = if (Test-Path -LiteralPath $stderrPath) {
                (Get-Content -LiteralPath $stderrPath -Tail 20 | Out-String).Trim()
            } else { '[stderr log missing]' }
            throw ("PayRail exited during startup (exit code {0}). stdout: {1} stderr: {2}" -f `
                $exitCode, $stdoutTail, $stderrTail)
        }

        $lastTcpListening = Test-TcpPort -Port $script:ApiPort
        if ($lastTcpListening) {
            try {
                $health = Invoke-Api -Method GET -Path '/healthz' -ExpectedStatus @(200)
                if ($health.Json.status -eq 'ok') {
                    Write-RunLog ("PayRail is healthy (PID {0}, TCP port {1})." -f `
                        $script:ApiProcess.Id, $script:ApiPort)
                    return
                }
                $lastHealthError = "HTTP $($health.StatusCode); response body: $($health.Body)"
            }
            catch {
                $lastHealthError = ($_ | Out-String).Trim()
            }
        }
        else {
            $lastHealthError = "TCP port $($script:ApiPort) is not accepting connections yet."
        }
        Start-Sleep -Milliseconds 500
    }

    $processExited = $script:ApiProcess.HasExited
    $stdoutTail = if (Test-Path -LiteralPath $stdoutPath) {
        (Get-Content -LiteralPath $stdoutPath -Tail 20 | Out-String).Trim()
    } else { '[stdout log missing]' }
    $stderrTail = if (Test-Path -LiteralPath $stderrPath) {
        (Get-Content -LiteralPath $stderrPath -Tail 20 | Out-String).Trim()
    } else { '[stderr log missing]' }

    throw ("PayRail health endpoint did not become ready within 90 seconds. PID={0}; exited={1}; TCP listening={2}; last health-check result={3}; stdout tail={4}; stderr tail={5}" -f `
        $script:ApiProcess.Id, $processExited, $lastTcpListening, $lastHealthError, $stdoutTail, $stderrTail)
}

function Start-Receiver {
    param([string]$Name, [int]$Port, [string]$Secret)
    $processEnvironment = @{
        HOST = '127.0.0.1'
        PORT = [string]$Port
        WEBHOOK_SIGNING_SECRET = $Secret
    }
    $process = Start-LoggedProcess -Name $Name `
        -Executable (Join-Path $script:BinDir 'webhook-receiver.exe') `
        -Environment $processEnvironment `
        -StdoutPath (Join-Path $script:ResultDir "$Name.stdout.log") `
        -StderrPath (Join-Path $script:ResultDir "$Name.stderr.log")
    try {
        Wait-TcpPort -Port $Port -TimeoutSeconds 15 -ProcessName $Name
        return $process
    }
    catch {
        Stop-LoggedProcess -Process $process -Name $Name
        throw
    }
}

function Wait-DeliveryStatus {
    param([string]$EndpointID, [string]$Status, [int]$TimeoutSeconds = 30)
    $deadline = (Get-Date).AddSeconds($TimeoutSeconds)
    do {
        $list = Invoke-Api -Method GET -Path "/v1/webhook_endpoints/$EndpointID/deliveries" -ExpectedStatus @(200)
        $found = @($list.Json.data | Where-Object { $_.status -eq $Status })
        if ($found.Count -gt 0) { return $found[0] }
        Start-Sleep -Milliseconds 400
    } while ((Get-Date) -lt $deadline)
    $statuses = @($list.Json.data | ForEach-Object { $_.status }) -join ', '
    throw "No delivery for endpoint $EndpointID reached '$Status' within $TimeoutSeconds seconds. Current statuses: $statuses"
}

function Invoke-DbQuery {
    param(
        [string]$Database,
        [string]$SQL,
        [string]$Name,
        [switch]$Scalar,
        [switch]$AllowFailure
    )
    $outputFile = Join-Path $script:ResultDir ("db-{0}.txt" -f $Name)
    $dockerArgs = @('compose', 'exec', '-T', 'postgres', 'psql', '-U', 'payrail', '-d', $Database, '-X', '-A', '-F', '|')
    if ($Scalar) {
        # -t suppresses headings and row-count footers. Scalar queries are then
        # parsed as a number rather than compared against psql's display table.
        $dockerArgs += '-t'
    }
    $dockerArgs += @('-c', $SQL)
    $ok = Invoke-NativeCommand -Name "DB query: $Name" -Executable 'docker' -Arguments $dockerArgs -OutputFile $outputFile -AllowFailure:$AllowFailure
    if (-not $ok) { return $null }
    $raw = Get-Content -LiteralPath $outputFile -Raw
    if (-not $Scalar) { return $raw }

    # .NET Framework's UTF8 writer may include a BOM. Remove it before
    # validating the one-line integer emitted by psql -A -t.
    $value = ($raw -replace '^\uFEFF', '').Trim()
    if ($value -notmatch '^-?\d+$') {
        throw "Scalar database query '$Name' returned a non-integer value: '$value'"
    }
    return [long]::Parse($value, [System.Globalization.CultureInfo]::InvariantCulture)
}

function Get-OutboxBacklogCount {
    # Use the runner's Windows-safe native process wrapper and keep polling
    # quiet; only the final drain outcome becomes an E2E check.
    $sql = "SELECT COUNT(*) FROM outbox_events WHERE status IN ('pending','processing');"
    $arguments = @('compose', 'exec', '-T', 'postgres', 'psql', '-U', 'payrail', '-d', $script:DatabaseName, '-X', '-A', '-t', '-c', $sql)
    $result = Invoke-NativeProcess -Executable 'docker' -Arguments $arguments
    if ($result.ExitCode -ne 0) {
        throw ("Outbox backlog query failed (exit {0}): {1}" -f $result.ExitCode, $result.StdErr.Trim())
    }
    $value = $result.StdOut.Trim()
    if ($value -notmatch '^\d+$') { throw "Outbox backlog query returned an unexpected value: '$value'" }
    return [int]$value
}

function Wait-ForOutboxDrain {
    param([int]$TimeoutSeconds = 90)
    $deadline = (Get-Date).AddSeconds($TimeoutSeconds)
    $backlog = Get-OutboxBacklogCount
    while ($backlog -gt 0 -and (Get-Date) -lt $deadline) {
        Start-Sleep -Milliseconds 500
        $backlog = Get-OutboxBacklogCount
    }
    return $backlog
}

function Get-CheckSnapshot {
    # Build a plain object[] by indexed access. Do not pipeline-enumerate a
    # .NET generic collection: some Windows PowerShell 5.1 builds throw
    # "Argument types do not match" in PSToObjectArrayBinder for this pattern.
    $snapshot = @()
    for ($i = 0; $i -lt $script:Checks.Count; $i++) {
        $snapshot += ,$script:Checks[$i]
    }
    return ,$snapshot
}

function Get-BenchmarkSummarySnapshot {
    $snapshot = @()
    for ($i = 0; $i -lt $script:BenchmarkSummaries.Count; $i++) {
        $snapshot += ,$script:BenchmarkSummaries[$i]
    }
    return ,$snapshot
}

function Get-Median {
    param([double[]]$Values)
    if ($null -eq $Values -or $Values.Count -eq 0) { return 0.0 }
    $sorted = @($Values | ForEach-Object { [double]$_ } | Sort-Object)
    $middle = [int][Math]::Floor($sorted.Count / 2)
    if (($sorted.Count % 2) -eq 1) { return [double]$sorted[$middle] }
    return ([double]$sorted[$middle - 1] + [double]$sorted[$middle]) / 2.0
}

function Write-SummaryFiles {
    $allChecks = Get-CheckSnapshot
    $failedCheckCount = 0
    $skippedCheckCount = 0
    for ($i = 0; $i -lt $allChecks.Count; $i++) {
        if ($allChecks[$i].status -eq 'FAIL') { $failedCheckCount++ }
        elseif ($allChecks[$i].status -eq 'SKIP') { $skippedCheckCount++ }
    }

    $summaryResult = 'PASS'
    if ($skippedCheckCount -gt 0) { $summaryResult = 'PASS_WITH_SKIPS' }
    if ($failedCheckCount -gt 0 -or $null -ne $script:FatalError) { $summaryResult = 'FAIL_OR_PARTIAL' }

    $summary = [ordered]@{
        project = 'PayRail'
        script_version = '2.0'
        started_at = $script:RunStarted.ToString('o')
        completed_at = (Get-Date).ToUniversalTime().ToString('o')
        result = $summaryResult
        api_base = $script:ApiBase
        test_database = $script:DatabaseName
        integration_test_database = $script:IntegrationDatabaseName
        go_version = $script:GoVersion
        docker_version = $script:DockerVersion
        race_toolchain = $script:RaceToolchainSummary
        benchmark_configuration = [ordered]@{
            warmup_seconds = $BenchmarkWarmupSeconds
            measurement_seconds = $BenchmarkDurationSeconds
            repetitions = $BenchmarkRepetitions
            concurrency = @($BenchmarkConcurrency)
        }
        benchmark_summaries = (Get-BenchmarkSummarySnapshot)
        checks = $allChecks
        fatal_error = $script:FatalError
    }

    $summaryPath = Join-Path $script:ResultDir 'summary.json'
    $summaryJson = ConvertTo-Json -InputObject $summary -Depth 30
    [System.IO.File]::WriteAllText($summaryPath, $summaryJson, [System.Text.Encoding]::UTF8)

    # StringBuilder avoids piping a generic List[string] through Out-File.
    $markdown = New-Object System.Text.StringBuilder
    [void]$markdown.AppendLine('# PayRail automated end-to-end test results')
    [void]$markdown.AppendLine('')
    [void]$markdown.AppendLine("- Result: **$($summary.result)**")
    [void]$markdown.AppendLine("- Started: $($summary.started_at)")
    [void]$markdown.AppendLine("- Completed: $($summary.completed_at)")
    [void]$markdown.AppendLine("- API: $($summary.api_base)")
    [void]$markdown.AppendLine("- Test database: $($summary.test_database)")
    [void]$markdown.AppendLine("- Integration-test database: $($summary.integration_test_database)")
    [void]$markdown.AppendLine("- Go: $($summary.go_version)")
    [void]$markdown.AppendLine("- Docker: $($summary.docker_version)")
    [void]$markdown.AppendLine("- Race toolchain: $($summary.race_toolchain)")
    [void]$markdown.AppendLine("- Benchmark: warm-up $BenchmarkWarmupSeconds s; measurement $BenchmarkDurationSeconds s; repetitions $BenchmarkRepetitions; concurrency $($BenchmarkConcurrency -join ', ')")
    [void]$markdown.AppendLine('')
    [void]$markdown.AppendLine('| Status | Test | Details |')
    [void]$markdown.AppendLine('|---|---|---|')

    for ($i = 0; $i -lt $allChecks.Count; $i++) {
        $check = $allChecks[$i]
        $details = ([string]$check.details).Replace('|', '\|').Replace("`r", ' ').Replace("`n", ' ')
        [void]$markdown.AppendLine("| $($check.status) | $($check.name) | $details |")
    }

    if ($script:FatalError) {
        [void]$markdown.AppendLine('')
        [void]$markdown.AppendLine('## Fatal error')
        [void]$markdown.AppendLine('')
        [void]$markdown.AppendLine('```text')
        [void]$markdown.AppendLine([string]$script:FatalError)
        [void]$markdown.AppendLine('```')
    }

    [void]$markdown.AppendLine('')
    [void]$markdown.AppendLine('## Files in this bundle')
    [void]$markdown.AppendLine('')
    [void]$markdown.AppendLine('- `api-transcript.jsonl`: HTTP requests/responses with webhook signing secrets redacted.')
    [void]$markdown.AppendLine('- `payrail-*.log`: PayRail process logs.')
    [void]$markdown.AppendLine('- `webhook-receiver-*.log`: sample receiver logs.')
    [void]$markdown.AppendLine('- `go-*.log`: Go test/build command output.')
    [void]$markdown.AppendLine('- `race-toolchain-probe/`: standalone C compiler and Go cgo/race probe sources and outputs.')
    [void]$markdown.AppendLine('- `db-*.txt`: database integrity checks and row snapshots.')
    [void]$markdown.AppendLine('- `metrics.txt`: Prometheus metrics captured at the end of the run.')
    [void]$markdown.AppendLine('- `benchmarks/*.json`: raw warm-up and measurement reports for every concurrency/repetition pair.')
    [void]$markdown.AppendLine('- `benchmark-summary.json`, `benchmark-summary.csv`: per-concurrency median and P99-range summaries.')

    $markdownPath = Join-Path $script:ResultDir 'summary.md'
    [System.IO.File]::WriteAllText($markdownPath, $markdown.ToString(), [System.Text.Encoding]::UTF8)
}

function Assert-JSONProperty {
    param($Object, [string]$Property, [string]$Message)
    if ($null -eq $Object -or $null -eq $Object.$Property) { throw $Message }
}

$script:RunStarted = Get-Date
$testZip = $null

try {
    Set-Location $script:ProjectRoot
    Initialize-HttpClient
    Write-RunLog "Project root: $script:ProjectRoot"
    Write-RunLog "Results directory: $script:ResultDir"

    if (-not (Get-Command go -ErrorAction SilentlyContinue)) { throw 'Go was not found on PATH. Install Go 1.23 or later.' }
    if (-not (Get-Command docker -ErrorAction SilentlyContinue)) { throw 'Docker CLI was not found on PATH. Install/start Docker Desktop.' }
    $script:GoVersion = (& go version 2>&1 | Out-String).Trim()
    $script:DockerVersion = (& docker --version 2>&1 | Out-String).Trim()
    Add-Check -Name 'Go and Docker prerequisites' -Status PASS -Details "$($script:GoVersion); $($script:DockerVersion)"

    if ($BenchmarkWarmupSeconds -lt 1 -or $BenchmarkWarmupSeconds -gt 60) {
        throw 'BenchmarkWarmupSeconds must be between 1 and 60 seconds.'
    }
    if ($BenchmarkDurationSeconds -lt 5 -or $BenchmarkDurationSeconds -gt 300) {
        throw 'BenchmarkDurationSeconds must be between 5 and 300 seconds.'
    }
    if ($BenchmarkRepetitions -lt 2 -or $BenchmarkRepetitions -gt 10) {
        throw 'BenchmarkRepetitions must be between 2 and 10.'
    }
    foreach ($level in $BenchmarkConcurrency) {
        if ($level -lt 1 -or $level -gt 100) { throw 'BenchmarkConcurrency values must be between 1 and 100.' }
    }

    # Always resolve/download modules so the postgres-tagged application can be built,
    # even when the caller skips the test suite.
    Invoke-NativeCommand -Name 'go mod tidy' -Executable 'go' -Arguments @('mod', 'tidy') -OutputFile (Join-Path $script:ResultDir 'go-mod-tidy.log') | Out-Null

    if (-not $SkipUnitTests) {
        Invoke-NativeCommand -Name 'Go unit tests' -Executable 'go' -Arguments @('test', './...') -OutputFile (Join-Path $script:ResultDir 'go-test.log') | Out-Null
        $cgoEnabled = (& go env CGO_ENABLED 2>&1 | Out-String).Trim()
        $raceEnvironment = Invoke-NativeProcess -Executable 'go' -Arguments @('env', '-json', 'GOOS', 'GOARCH', 'CGO_ENABLED', 'CC', 'GOROOT')
        $raceEnvironmentPath = Join-Path $script:ResultDir 'go-race-toolchain.json'
        [System.IO.File]::WriteAllText($raceEnvironmentPath, $raceEnvironment.StdOut, [System.Text.Encoding]::UTF8)
        $ccSetting = (& go env CC 2>&1 | Out-String).Trim()
        $ccName = ''
        $ccExtraArguments = @()
        if ($ccSetting -match '^\s*"([^"]+)"\s*(.*)$') {
            $ccName = $matches[1]
            $extraText = $matches[2].Trim()
            if ($extraText) { $ccExtraArguments = @($extraText -split '\s+') }
        }
        elseif ($ccSetting) {
            $ccTokens = @($ccSetting -split '\s+' | Where-Object { -not [string]::IsNullOrWhiteSpace($_) })
            $ccName = $ccTokens[0]
            if ($ccTokens.Count -gt 1) { $ccExtraArguments = @($ccTokens[1..($ccTokens.Count - 1)]) }
        }
        $script:RaceToolchainSummary = "CGO_ENABLED=$cgoEnabled; CC=$ccSetting"
        $ccCommand = $null
        $ccExecutable = $null
        if ($ccName) { $ccCommand = Get-Command $ccName -ErrorAction SilentlyContinue }
        if ($ccCommand) {
            $ccExecutable = $ccCommand.Path
            if (-not $ccExecutable) { $ccExecutable = $ccCommand.Source }
        }
        if ($ccExecutable) {
            $ccVersion = Invoke-NativeProcess -Executable $ccExecutable -Arguments @('--version')
            $ccTarget = Invoke-NativeProcess -Executable $ccExecutable -Arguments @('-dumpmachine')
            $ccSearch = Invoke-NativeProcess -Executable $ccExecutable -Arguments @('-print-search-dirs')
            [System.IO.File]::WriteAllText((Join-Path $script:ResultDir 'go-race-compiler.txt'), ($ccVersion.StdOut + "`n" + $ccVersion.StdErr), [System.Text.Encoding]::UTF8)
            [System.IO.File]::WriteAllText((Join-Path $script:ResultDir 'go-race-compiler-target.txt'), ($ccTarget.StdOut + "`n" + $ccTarget.StdErr), [System.Text.Encoding]::UTF8)
            [System.IO.File]::WriteAllText((Join-Path $script:ResultDir 'go-race-compiler-search-paths.txt'), ($ccSearch.StdOut + "`n" + $ccSearch.StdErr), [System.Text.Encoding]::UTF8)
        }
        else {
            [System.IO.File]::WriteAllText((Join-Path $script:ResultDir 'go-race-compiler.txt'), "Compiler command '$ccSetting' was not resolved on PATH.", [System.Text.Encoding]::UTF8)
        }

        if ($cgoEnabled -eq '1') {
            $raceProbe = Invoke-RaceToolchainProbe -CompilerExecutable $ccExecutable -CompilerExtraArguments $ccExtraArguments
            $script:RaceToolchainSummary += "; C compiler=$($raceProbe.CCompilerStatus); Go cgo=$($raceProbe.CgoStatus); Go cgo/race=$($raceProbe.CgoRaceStatus)"
            $raceLog = Join-Path $script:ResultDir 'go-test-race.log'
            $raceResult = Invoke-NativeProcess -Executable 'go' -Arguments @('test', '-race', './...')
            [System.IO.File]::WriteAllText($raceLog, $raceResult.StdOut, [System.Text.Encoding]::UTF8)
            [System.IO.File]::WriteAllText("$raceLog.stderr", $raceResult.StdErr, [System.Text.Encoding]::UTF8)
            $raceOutput = $raceResult.StdOut + "`n" + $raceResult.StdErr
            if ($raceResult.ExitCode -eq 0) {
                Add-Check -Name 'Go race detector' -Status PASS
            }
            elseif ($raceOutput -match '(?i)ThreadSanitizer failed to allocate.*error code: 87') {
                Add-Check -Name 'Go race detector' -Status SKIP -Details 'Windows ThreadSanitizer could not reserve its shadow-memory region (error 87); rerun under Linux/WSL or CI. No data race was reported.'
            }
            else {
                # A cgo.exe exit alone is not enough to identify a compiler or
                # linker problem. Capture Go's exact commands and tool output
                # without treating an unexplained failure as an environment skip.
                $raceTrace = Invoke-NativeProcess -Executable 'go' -Arguments @('test', '-race', '-x', './...')
                [System.IO.File]::WriteAllText((Join-Path $script:ResultDir 'go-test-race-trace.log'), $raceTrace.StdOut, [System.Text.Encoding]::UTF8)
                [System.IO.File]::WriteAllText((Join-Path $script:ResultDir 'go-test-race-trace.log.stderr'), $raceTrace.StdErr, [System.Text.Encoding]::UTF8)
                Add-Check -Name 'Go race detector' -Status FAIL -Details ("exit code {0}; see go-test-race.log, go-test-race.log.stderr, go-test-race-trace.log, and go-race-toolchain.json" -f $raceResult.ExitCode)
            }
        }
        else {
            Add-Check -Name 'Go race detector' -Status SKIP -Details "Race detector requires cgo; CGO_ENABLED=$cgoEnabled. Toolchain diagnostics saved in go-race-toolchain.json."
        }
        Invoke-NativeCommand -Name 'Go vet' -Executable 'go' -Arguments @('vet', './...') -OutputFile (Join-Path $script:ResultDir 'go-vet.log') | Out-Null
    }
    else {
        Add-Check -Name 'Go unit/race/vet checks' -Status SKIP -Details 'Skipped by -SkipUnitTests.'
    }

    $selectedPorts = New-Object 'System.Collections.ArrayList'
    while ($selectedPorts.Count -lt 3) {
        $candidatePort = Get-FreeTcpPort
        if (-not $selectedPorts.Contains($candidatePort)) {
            [void]$selectedPorts.Add($candidatePort)
        }
    }
    $script:ApiPort = $selectedPorts[0]
    $script:GoodReceiverPort = $selectedPorts[1]
    $script:BadReceiverPort = $selectedPorts[2]
    $script:ApiBase = "http://127.0.0.1:$($script:ApiPort)"

    Write-RunLog 'Starting the Compose PostgreSQL service (the existing volume is preserved).'
    Invoke-NativeCommand -Name 'Start PostgreSQL Compose service' -Executable 'docker' -Arguments @('compose', 'up', '-d', 'postgres') -OutputFile (Join-Path $script:ResultDir 'docker-compose-up.log') | Out-Null

    $pgReady = $false
    $pgLastDiagnostic = 'No readiness probe completed.'
    for ($i = 0; $i -lt 60; $i++) {
        try {
            $pgProbe = Invoke-NativeProcess -Executable 'docker' -Arguments @(
                'compose', 'exec', '-T', 'postgres', 'pg_isready', '-U', 'payrail', '-d', 'payrail'
            )
            if ($pgProbe.ExitCode -eq 0) {
                $pgReady = $true
                break
            }
            $pgLastDiagnostic = ("exit code {0}; stdout: {1}; stderr: {2}" -f `
                $pgProbe.ExitCode, $pgProbe.StdOut.Trim(), $pgProbe.StdErr.Trim())
        }
        catch {
            $pgLastDiagnostic = $_.Exception.Message
        }
        Start-Sleep -Seconds 1
    }
    Assert-True $pgReady ("PostgreSQL did not become ready within 60 seconds. Last probe: {0}" -f $pgLastDiagnostic)
    Add-Check -Name 'PostgreSQL readiness' -Status PASS

    $script:DatabaseName = 'payrail_e2e_' + $script:RunStamp.Replace('-', '')
    $script:IntegrationDatabaseName = $script:DatabaseName + '_it'
    Invoke-NativeCommand -Name 'Create isolated E2E database' -Executable 'docker' -Arguments @('compose', 'exec', '-T', 'postgres', 'createdb', '-U', 'payrail', $script:DatabaseName) -OutputFile (Join-Path $script:ResultDir 'db-create-e2e.log') | Out-Null
    Invoke-NativeCommand -Name 'Create isolated integration-test database' -Executable 'docker' -Arguments @('compose', 'exec', '-T', 'postgres', 'createdb', '-U', 'payrail', $script:IntegrationDatabaseName) -OutputFile (Join-Path $script:ResultDir 'db-create-integration.log') | Out-Null

    $script:DatabaseURL = "postgres://payrail:payrail_dev_password@127.0.0.1:5432/$($script:DatabaseName)?sslmode=disable"
    $integrationURL = "postgres://payrail:payrail_dev_password@127.0.0.1:5432/$($script:IntegrationDatabaseName)?sslmode=disable"

    if (-not $SkipUnitTests) {
        Invoke-NativeCommand -Name 'PostgreSQL-tagged integration tests' -Executable 'go' -Arguments @('test', '-tags', 'postgres', './internal/store') -OutputFile (Join-Path $script:ResultDir 'go-test-postgres.log') -Environment @{ PAYRAIL_TEST_DATABASE_URL = $integrationURL } -AllowFailure | Out-Null
    }
    else {
        Add-Check -Name 'PostgreSQL-tagged integration tests' -Status SKIP -Details 'Skipped by -SkipUnitTests.'
    }

    $payrailExe = Join-Path $script:BinDir 'payrail.exe'
    $receiverExe = Join-Path $script:BinDir 'webhook-receiver.exe'
    $loadtestExe = Join-Path $script:BinDir 'loadtest.exe'
    Invoke-NativeCommand -Name 'Build PostgreSQL-enabled PayRail API' -Executable 'go' -Arguments @('build', '-tags', 'postgres', '-o', $payrailExe, './cmd/payrail') -OutputFile (Join-Path $script:ResultDir 'go-build-payrail.log') | Out-Null
    Invoke-NativeCommand -Name 'Build webhook receiver' -Executable 'go' -Arguments @('build', '-o', $receiverExe, './cmd/webhook-receiver') -OutputFile (Join-Path $script:ResultDir 'go-build-receiver.log') | Out-Null
    Invoke-NativeCommand -Name 'Build load-test client' -Executable 'go' -Arguments @('build', '-o', $loadtestExe, './cmd/loadtest') -OutputFile (Join-Path $script:ResultDir 'go-build-loadtest.log') | Out-Null

    $script:ApiEnvironment = @{
        HOST = '127.0.0.1'
        PORT = [string]$script:ApiPort
        LOG_LEVEL = 'debug'
        DATABASE_URL = $script:DatabaseURL
        PROCESSING_FEE_BPS = '290'
        PAYRAIL_ENABLE_FAULT_INJECTION = 'true'
        WEBHOOK_POLL_INTERVAL = '250ms'
        WEBHOOK_BATCH_SIZE = '20'
        WEBHOOK_CONCURRENCY = '5'
        WEBHOOK_LEASE_DURATION = '8s'
        WEBHOOK_REQUEST_TIMEOUT = '1s'
        WEBHOOK_BASE_RETRY_DELAY = '300ms'
        WEBHOOK_MAX_RETRY_DELAY = '1s'
        WEBHOOK_MAX_ATTEMPTS = '2'
        RECONCILIATION_POLL_INTERVAL = '500ms'
        RECONCILIATION_BATCH_SIZE = '100'
    }
    Start-PayRailProcess -LogSuffix 'initial'
    Add-Check -Name 'PayRail PostgreSQL startup and health check' -Status PASS -Details $script:ApiBase

    # Test 1: API-level idempotency, including persistence-compatible response replay.
    $null = Invoke-Stage -Name 'API idempotency: replay and request fingerprint conflict' -Action {
        $body = '{"customer_id":"e2e_idempotency","type":"card","test_scenario":"success"}'
        $first = Invoke-Api -Method POST -Path '/v1/payment_methods' -Body $body -Key 'e2e-idempotency-method-01' -ExpectedStatus @(201)
        $replay = Invoke-Api -Method POST -Path '/v1/payment_methods' -Body $body -Key 'e2e-idempotency-method-01' -ExpectedStatus @(201)
        Assert-Equal $first.Json.id $replay.Json.id 'Idempotent replay must return the same PaymentMethod ID'
        Assert-Equal $replay.Headers['Idempotency-Replayed'] 'true' 'Replay response header'
        $different = '{"customer_id":"e2e_idempotency","type":"card","test_scenario":"decline"}'
        $conflict = Invoke-Api -Method POST -Path '/v1/payment_methods' -Body $different -Key 'e2e-idempotency-method-01' -ExpectedStatus @(409)
        Assert-Equal $conflict.Json.error.code 'idempotency_key_reused' 'Different body must be rejected'
        $script:State.IdempotencyMethodID = $first.Json.id
        $script:State.IdempotencyBody = $body
    }

    # Test 2: Register a healthy receiver before payment events are generated.
    $null = Invoke-Stage -Name 'Register webhook endpoint and start signed receiver' -Action {
        $url = "http://127.0.0.1:$($script:GoodReceiverPort)/webhooks"
        $body = @{ url = $url; event_types = @('*') } | ConvertTo-Json -Compress
        $endpoint = Invoke-Api -Method POST -Path '/v1/webhook_endpoints' -Body $body -Key 'e2e-good-webhook-endpoint' -ExpectedStatus @(201)
        $script:State.GoodEndpoint = $endpoint.Json.data.id
        $script:State.GoodSecret = $endpoint.Json.signing_secret
        Assert-True (-not [string]::IsNullOrWhiteSpace($script:State.GoodSecret)) 'Endpoint creation must return a signing secret.'
        $script:GoodReceiverProcess = Start-Receiver -Name 'webhook-receiver-good' -Port $script:GoodReceiverPort -Secret $script:State.GoodSecret
        $unsignedBody = '{"id":"evt_unsigned_test","type":"payment_intent.succeeded"}'
        $unsigned = Invoke-HttpRequest -Method POST -Uri $url -Body $unsignedBody
        Assert-Equal $unsigned.StatusCode 401 'Receiver must reject an unsigned event'
        $endpointRead = Invoke-Api -Method GET -Path "/v1/webhook_endpoints/$($script:State.GoodEndpoint)" -ExpectedStatus @(200)
        Assert-Equal $endpointRead.Json.data.id $script:State.GoodEndpoint 'Webhook endpoint retrieval'
        $endpointList = Invoke-Api -Method GET -Path '/v1/webhook_endpoints' -ExpectedStatus @(200)
        Assert-True (@($endpointList.Json.data | Where-Object { $_.id -eq $script:State.GoodEndpoint }).Count -eq 1) 'Webhook endpoint should appear in endpoint listing.'
    }

    # Test 3: Normal automatic payment and initial capture accounting.
    $null = Invoke-Stage -Name 'Automatic successful payment, capture, fee and attempt retrieval' -Action {
        $pm = New-PaymentMethod -Customer 'e2e_main_customer' -Scenario 'success' -Key 'e2e-main-pm'
        $pi = New-PaymentIntent -Customer 'e2e_main_customer' -Amount 49900 -Key 'e2e-main-pi'
        $confirmBody = @{ payment_method_id = $pm.id } | ConvertTo-Json -Compress
        $confirmed = Invoke-Api -Method POST -Path "/v1/payment_intents/$($pi.id)/confirm" -Body $confirmBody -Key 'e2e-main-confirm' -ExpectedStatus @(200)
        Assert-Equal $confirmed.Json.status 'succeeded' 'Automatic payment status'
        Assert-Equal $confirmed.Json.amount_received 49900 'Captured amount'
        $capture = Invoke-Api -Method GET -Path "/v1/payment_intents/$($pi.id)/capture" -ExpectedStatus @(200)
        Assert-Equal $capture.Json.amount 49900 'Gross capture amount'
        Assert-Equal $capture.Json.fee_amount 1447 'Processing fee at 290 BPS'
        Assert-Equal $capture.Json.net_amount 48453 'Net merchant amount'
        $attempts = Invoke-Api -Method GET -Path "/v1/payment_intents/$($pi.id)/attempts" -ExpectedStatus @(200)
        Assert-Equal @($attempts.Json.data).Count 1 'Successful payment attempt count'
        $getPI = Invoke-Api -Method GET -Path "/v1/payment_intents/$($pi.id)" -ExpectedStatus @(200)
        Assert-Equal $getPI.Json.id $pi.id 'PaymentIntent retrieval'
        $getPM = Invoke-Api -Method GET -Path "/v1/payment_methods/$($pm.id)" -ExpectedStatus @(200)
        Assert-Equal $getPM.Json.id $pm.id 'PaymentMethod retrieval'
        $deadline = (Get-Date).AddSeconds(20)
        $successDelivery = $null
        do {
            $hookDeliveries = Invoke-Api -Method GET -Path "/v1/webhook_endpoints/$($script:State.GoodEndpoint)/deliveries" -ExpectedStatus @(200)
            $successDelivery = @($hookDeliveries.Json.data | Where-Object { $_.event_id -and $_.event_type -eq 'payment_intent.succeeded' -and $_.status -eq 'delivered' }) | Select-Object -First 1
            if ($null -eq $successDelivery) { Start-Sleep -Milliseconds 300 }
        } while ($null -eq $successDelivery -and (Get-Date) -lt $deadline)
        Assert-True ($null -ne $successDelivery) 'Healthy receiver did not accept a signed payment_intent.succeeded event.'
        $script:State.MainPaymentMethod = $pm
        $script:State.MainPaymentIntent = $pi
        $script:State.MainCapture = $capture.Json
    }

    # Test 4: A declined attempt can be retried with another method on the same intent.
    $null = Invoke-Stage -Name 'Declined payment followed by successful retry' -Action {
        $declinedPM = New-PaymentMethod -Customer 'e2e_retry_customer' -Scenario 'decline' -Key 'e2e-retry-decline-pm'
        $successPM = New-PaymentMethod -Customer 'e2e_retry_customer' -Scenario 'success' -Key 'e2e-retry-success-pm'
        $pi = New-PaymentIntent -Customer 'e2e_retry_customer' -Amount 19900 -Key 'e2e-retry-pi'
        $body1 = @{ payment_method_id = $declinedPM.id } | ConvertTo-Json -Compress
        $first = Invoke-Api -Method POST -Path "/v1/payment_intents/$($pi.id)/confirm" -Body $body1 -Key 'e2e-retry-confirm-1' -ExpectedStatus @(200)
        Assert-Equal $first.Json.status 'requires_payment_method' 'Declined attempt should return to requires_payment_method'
        Assert-Equal $first.Json.last_payment_error.code 'card_declined' 'Decline error code'
        $body2 = @{ payment_method_id = $successPM.id } | ConvertTo-Json -Compress
        $second = Invoke-Api -Method POST -Path "/v1/payment_intents/$($pi.id)/confirm" -Body $body2 -Key 'e2e-retry-confirm-2' -ExpectedStatus @(200)
        Assert-Equal $second.Json.status 'succeeded' 'Second attempt should succeed'
        $attempts = Invoke-Api -Method GET -Path "/v1/payment_intents/$($pi.id)/attempts" -ExpectedStatus @(200)
        Assert-Equal @($attempts.Json.data).Count 2 'There should be two attempts'
        $script:State.RetryPaymentIntent = $pi
    }

    # Test 5: Automatic confirmation with simulated authentication.
    $null = Invoke-Stage -Name 'Automatic confirmation with additional authentication' -Action {
        $pm = New-PaymentMethod -Customer 'e2e_3ds_customer' -Scenario 'requires_action' -Key 'e2e-3ds-pm'
        $pi = New-PaymentIntent -Customer 'e2e_3ds_customer' -Amount 25000 -Key 'e2e-3ds-pi'
        $confirmBody = @{ payment_method_id = $pm.id } | ConvertTo-Json -Compress
        $first = Invoke-Api -Method POST -Path "/v1/payment_intents/$($pi.id)/confirm" -Body $confirmBody -Key 'e2e-3ds-confirm' -ExpectedStatus @(200)
        Assert-Equal $first.Json.status 'requires_action' '3DS-style confirmation state'
        Assert-Equal $first.Json.next_action.type 'simulated_3ds' 'Authentication action type'
        $completed = Invoke-Api -Method POST -Path "/v1/payment_intents/$($pi.id)/complete_action" -Body '{}' -Key 'e2e-3ds-complete' -ExpectedStatus @(200)
        Assert-Equal $completed.Json.status 'succeeded' 'Automatic flow after authentication'
        $script:State.ThreeDSPaymentIntent = $pi
    }

    # Test 6: Manual confirmation plus partial capture.
    $null = Invoke-Stage -Name 'Manual confirmation, authentication and partial capture' -Action {
        $pm = New-PaymentMethod -Customer 'e2e_manual_customer' -Scenario 'requires_action' -Key 'e2e-manual-pm'
        $pi = New-PaymentIntent -Customer 'e2e_manual_customer' -Amount 49900 -CaptureMethod 'manual' -ConfirmationMethod 'manual' -Key 'e2e-manual-pi'
        $body = @{ payment_method_id = $pm.id } | ConvertTo-Json -Compress
        $first = Invoke-Api -Method POST -Path "/v1/payment_intents/$($pi.id)/confirm" -Body $body -Key 'e2e-manual-confirm-1' -ExpectedStatus @(200)
        Assert-Equal $first.Json.status 'requires_action' 'Manual confirmation first state'
        $action = Invoke-Api -Method POST -Path "/v1/payment_intents/$($pi.id)/complete_action" -Body '{}' -Key 'e2e-manual-action' -ExpectedStatus @(200)
        Assert-Equal $action.Json.status 'requires_confirmation' 'Manual confirmation must return to requires_confirmation'
        $second = Invoke-Api -Method POST -Path "/v1/payment_intents/$($pi.id)/confirm" -Body $body -Key 'e2e-manual-confirm-2' -ExpectedStatus @(200)
        Assert-Equal $second.Json.status 'requires_capture' 'Manual authorization state'
        Assert-Equal $second.Json.amount_capturable 49900 'Amount capturable'
        $captured = Invoke-Api -Method POST -Path "/v1/payment_intents/$($pi.id)/capture" -Body '{"amount_to_capture":42000}' -Key 'e2e-manual-partial-capture' -ExpectedStatus @(200)
        Assert-Equal $captured.Json.status 'succeeded' 'Partial capture should succeed'
        Assert-Equal $captured.Json.amount_received 42000 'Partial captured amount'
        $capture = Invoke-Api -Method GET -Path "/v1/payment_intents/$($pi.id)/capture" -ExpectedStatus @(200)
        Assert-Equal $capture.Json.fee_amount 1218 'Partial capture fee'
        Assert-Equal $capture.Json.net_amount 40782 'Partial capture net amount'
        $script:State.ManualPaymentIntent = $pi
    }

    # Test 7: Cancellation after authorization and before capture.
    $null = Invoke-Stage -Name 'Cancel an authorized but uncaptured payment' -Action {
        $pm = New-PaymentMethod -Customer 'e2e_cancel_customer' -Scenario 'success' -Key 'e2e-cancel-pm'
        $pi = New-PaymentIntent -Customer 'e2e_cancel_customer' -Amount 15000 -CaptureMethod 'manual' -Key 'e2e-cancel-pi'
        $body = @{ payment_method_id = $pm.id } | ConvertTo-Json -Compress
        $authorized = Invoke-Api -Method POST -Path "/v1/payment_intents/$($pi.id)/confirm" -Body $body -Key 'e2e-cancel-confirm' -ExpectedStatus @(200)
        Assert-Equal $authorized.Json.status 'requires_capture' 'Authorization before cancellation'
        $canceled = Invoke-Api -Method POST -Path "/v1/payment_intents/$($pi.id)/cancel" -Body '{}' -Key 'e2e-cancel-operation' -ExpectedStatus @(200)
        Assert-Equal $canceled.Json.status 'canceled' 'Canceled PaymentIntent state'
    }

    # Test 8: Ambiguous processor outcome recovered by polling reconciliation.
    $null = Invoke-Stage -Name 'Ambiguous authorization reconciles to success' -Action {
        $pm = New-PaymentMethod -Customer 'e2e_ambiguous_customer' -Scenario 'ambiguous' -Key 'e2e-ambiguous-pm'
        $pi = New-PaymentIntent -Customer 'e2e_ambiguous_customer' -Amount 30000 -Key 'e2e-ambiguous-pi'
        $body = @{ payment_method_id = $pm.id } | ConvertTo-Json -Compress
        $first = Invoke-Api -Method POST -Path "/v1/payment_intents/$($pi.id)/confirm" -Body $body -Key 'e2e-ambiguous-confirm' -ExpectedStatus @(200)
        Assert-Equal $first.Json.status 'processing' 'Ambiguous outcome must remain processing initially'
        $recovered = Wait-PaymentStatus -ID $pi.id -Expected 'succeeded' -TimeoutSeconds 30
        Assert-Equal $recovered.amount_received 30000 'Reconciled captured amount'
        $script:State.AmbiguousPaymentIntent = $pi
    }

    # Test 9: Post-success response loss and reconciliation for all three processor operations.
    $null = Invoke-Stage -Name 'Authorization response-loss fault and recovery' -Action {
        $fault = Invoke-Api -Method POST -Path '/debug/faults' -Body '{"operation":"authorize","count":1}' -ExpectedStatus @(202)
        Assert-Equal $fault.Json.status 'scheduled' 'Authorization fault scheduling'
        $pm = New-PaymentMethod -Customer 'e2e_fault_auth_customer' -Scenario 'success' -Key 'e2e-fault-auth-pm'
        $pi = New-PaymentIntent -Customer 'e2e_fault_auth_customer' -Amount 25000 -Key 'e2e-fault-auth-pi'
        $body = @{ payment_method_id = $pm.id } | ConvertTo-Json -Compress
        $first = Invoke-Api -Method POST -Path "/v1/payment_intents/$($pi.id)/confirm" -Body $body -Key 'e2e-fault-auth-confirm' -ExpectedStatus @(200)
        Assert-Equal $first.Json.status 'processing' 'Lost authorization response should leave processing state'
        $done = Wait-PaymentStatus -ID $pi.id -Expected 'succeeded' -TimeoutSeconds 30
        Assert-Equal $done.status 'succeeded' 'Authorization reconciliation result'
        $script:State.FaultAuthorizationPI = $pi
    }

    $null = Invoke-Stage -Name 'Capture response-loss fault and recovery' -Action {
        $pm = New-PaymentMethod -Customer 'e2e_fault_capture_customer' -Scenario 'success' -Key 'e2e-fault-capture-pm'
        $pi = New-PaymentIntent -Customer 'e2e_fault_capture_customer' -Amount 49900 -CaptureMethod 'manual' -Key 'e2e-fault-capture-pi'
        $body = @{ payment_method_id = $pm.id } | ConvertTo-Json -Compress
        $authorized = Invoke-Api -Method POST -Path "/v1/payment_intents/$($pi.id)/confirm" -Body $body -Key 'e2e-fault-capture-confirm' -ExpectedStatus @(200)
        Assert-Equal $authorized.Json.status 'requires_capture' 'Manual authorization before faulted capture'
        $fault = Invoke-Api -Method POST -Path '/debug/faults' -Body '{"operation":"capture","count":1}' -ExpectedStatus @(202)
        $first = Invoke-Api -Method POST -Path "/v1/payment_intents/$($pi.id)/capture" -Body '{"amount_to_capture":40000}' -Key 'e2e-fault-capture-operation' -ExpectedStatus @(200)
        Assert-Equal $first.Json.status 'processing' 'Lost capture response should leave processing state'
        $done = Wait-PaymentStatus -ID $pi.id -Expected 'succeeded' -TimeoutSeconds 30
        Assert-Equal $done.amount_received 40000 'Recovered partial capture amount'
        $capture = Invoke-Api -Method GET -Path "/v1/payment_intents/$($pi.id)/capture" -ExpectedStatus @(200)
        Assert-Equal $capture.Json.amount 40000 'Persisted partial capture amount'
        $script:State.FaultCapturePI = $pi
    }

    # Test 10: Webhook fan-out, signed delivery, dead-letter and replay.
    $null = Invoke-Stage -Name 'Webhook fan-out, retry, dead-letter and replay' -Action {
        $badURL = "http://127.0.0.1:$($script:BadReceiverPort)/webhooks"
        $badBody = @{ url = $badURL; event_types = @('payment_intent.succeeded') } | ConvertTo-Json -Compress
        $badEndpoint = Invoke-Api -Method POST -Path '/v1/webhook_endpoints' -Body $badBody -Key 'e2e-bad-webhook-endpoint' -ExpectedStatus @(201)
        $script:State.BadEndpoint = $badEndpoint.Json.data.id
        $script:State.BadSecret = $badEndpoint.Json.signing_secret

        $pm = New-PaymentMethod -Customer 'e2e_webhook_customer' -Scenario 'success' -Key 'e2e-webhook-pm'
        $pi = New-PaymentIntent -Customer 'e2e_webhook_customer' -Amount 10000 -Key 'e2e-webhook-pi'
        $body = @{ payment_method_id = $pm.id } | ConvertTo-Json -Compress
        $done = Invoke-Api -Method POST -Path "/v1/payment_intents/$($pi.id)/confirm" -Body $body -Key 'e2e-webhook-confirm' -ExpectedStatus @(200)
        Assert-Equal $done.Json.status 'succeeded' 'Webhook test payment should succeed'

        $dead = Wait-DeliveryStatus -EndpointID $script:State.BadEndpoint -Status 'dead_letter' -TimeoutSeconds 30
        $script:State.DeadLetterDeliveryID = $dead.id
        Assert-True ($dead.attempts -ge 2) 'Dead-letter delivery should have exhausted at least two attempts.'

        $script:BadReceiverProcess = Start-Receiver -Name 'webhook-receiver-recovered' -Port $script:BadReceiverPort -Secret $script:State.BadSecret
        $replay = Invoke-Api -Method POST -Path "/v1/webhook_deliveries/$($dead.id)/replay" -Body '{}' -Key 'e2e-webhook-replay' -ExpectedStatus @(202)
        $script:State.ReplayedDelivery = Wait-DeliveryStatus -EndpointID $script:State.BadEndpoint -Status 'delivered' -TimeoutSeconds 20
        Assert-Equal $script:State.ReplayedDelivery.replay_count 1 'Replay count'
        $deliveryRead = Invoke-Api -Method GET -Path "/v1/webhook_deliveries/$($dead.id)" -ExpectedStatus @(200)
        Assert-Equal $deliveryRead.Json.data.status 'delivered' 'Individual delivery retrieval after replay'
        $attempts = Invoke-Api -Method GET -Path "/v1/webhook_deliveries/$($dead.id)/attempts" -ExpectedStatus @(200)
        Assert-True (@($attempts.Json.data).Count -ge 3) 'Attempt history should retain failed and replayed deliveries.'
        $disable = Invoke-Api -Method POST -Path "/v1/webhook_endpoints/$($script:State.BadEndpoint)/disable" -Body '{}' -Key 'e2e-bad-endpoint-disable' -ExpectedStatus @(200)
        Assert-Equal $disable.Json.enabled $false 'Endpoint disable operation'
        $enable = Invoke-Api -Method POST -Path "/v1/webhook_endpoints/$($script:State.BadEndpoint)/enable" -Body '{}' -Key 'e2e-bad-endpoint-enable' -ExpectedStatus @(200)
        Assert-Equal $enable.Json.enabled $true 'Endpoint enable operation'
        $script:State.WebhookTestPI = $pi
    }

    # Test 11: Refund response-loss and financial lifecycle.
    $null = Invoke-Stage -Name 'Refund response-loss recovery and refund accounting' -Action {
        $fault = Invoke-Api -Method POST -Path '/debug/faults' -Body '{"operation":"refund","count":1}' -ExpectedStatus @(202)
        $pm = New-PaymentMethod -Customer 'e2e_fault_refund_customer' -Scenario 'success' -Key 'e2e-fault-refund-pm'
        $pi = New-PaymentIntent -Customer 'e2e_fault_refund_customer' -Amount 20000 -Key 'e2e-fault-refund-pi'
        $body = @{ payment_method_id = $pm.id } | ConvertTo-Json -Compress
        $paid = Invoke-Api -Method POST -Path "/v1/payment_intents/$($pi.id)/confirm" -Body $body -Key 'e2e-fault-refund-confirm' -ExpectedStatus @(200)
        Assert-Equal $paid.Json.status 'succeeded' 'Refund test source payment'
        $refundBody = @{ payment_intent_id = $pi.id; amount = 5000; reason = 'requested_by_customer' } | ConvertTo-Json -Compress
        $created = Invoke-Api -Method POST -Path '/v1/refunds' -Body $refundBody -Key 'e2e-fault-refund-operation' -ExpectedStatus @(202)
        Assert-Equal $created.Json.status 'pending' 'Lost refund response should leave pending refund'
        $done = Wait-RefundStatus -ID $created.Json.id -Expected 'succeeded' -TimeoutSeconds 30
        Assert-Equal $done.amount 5000 'Recovered refund amount'
        $piAfter = Invoke-Api -Method GET -Path "/v1/payment_intents/$($pi.id)" -ExpectedStatus @(200)
        Assert-Equal $piAfter.Json.amount_refunded 5000 'PaymentIntent refunded total'
        Assert-Equal $piAfter.Json.amount_refund_pending 0 'No refund should remain pending'
        $script:State.FaultRefundPI = $pi
        $script:State.FaultRefund = $done
    }

    # Test 12: Partial refund, balance derivation, settlement and payout.
    $null = Invoke-Stage -Name 'Ledger balance, settlement, payout and journal invariants' -Action {
        $mainRefundBody = @{ payment_intent_id = $script:State.MainPaymentIntent.id; amount = 10000; reason = 'requested_by_customer' } | ConvertTo-Json -Compress
        $mainRefundResponse = Invoke-Api -Method POST -Path '/v1/refunds' -Body $mainRefundBody -Key 'e2e-main-refund-100' -ExpectedStatus @(201, 202)
        $mainRefund = Wait-RefundStatus -ID $mainRefundResponse.Json.id -Expected 'succeeded' -TimeoutSeconds 30
        Assert-Equal $mainRefund.amount 10000 'Main partial refund amount'
        $refundReplay = Invoke-Api -Method POST -Path '/v1/refunds' -Body $mainRefundBody -Key 'e2e-main-refund-100' -ExpectedStatus @($mainRefundResponse.StatusCode)
        Assert-Equal $refundReplay.Json.id $mainRefund.id 'Refund idempotent replay must not create another refund'
        $refundList = Invoke-Api -Method GET -Path "/v1/payment_intents/$($script:State.MainPaymentIntent.id)/refunds" -ExpectedStatus @(200)
        Assert-True (@($refundList.Json.data | Where-Object { $_.id -eq $mainRefund.id }).Count -eq 1) 'Refund should appear in PaymentIntent refund history.'

        $before = Invoke-Api -Method GET -Path '/v1/balance?currency=INR' -ExpectedStatus @(200)
        Assert-True ($before.Json.pending -gt 0) 'There should be positive pending merchant balance before settlement.'
        $settlementBody = '{"merchant_id":"merch_demo","currency":"INR"}'
        $settlement = Invoke-Api -Method POST -Path '/v1/settlement_batches' -Body $settlementBody -Key 'e2e-settlement-INR' -ExpectedStatus @(201)
        Assert-Equal $settlement.Json.amount $before.Json.pending 'Settlement should move the pre-settlement pending balance'
        $settlementRead = Invoke-Api -Method GET -Path "/v1/settlement_batches/$($settlement.Json.id)" -ExpectedStatus @(200)
        Assert-Equal $settlementRead.Json.id $settlement.Json.id 'Settlement batch retrieval'
        $settlementReplay = Invoke-Api -Method POST -Path '/v1/settlement_batches' -Body $settlementBody -Key 'e2e-settlement-INR' -ExpectedStatus @(201)
        Assert-Equal $settlementReplay.Json.id $settlement.Json.id 'Settlement idempotency replay'
        $afterSettlement = Invoke-Api -Method GET -Path '/v1/balance?currency=INR' -ExpectedStatus @(200)
        Assert-Equal $afterSettlement.Json.pending 0 'Pending balance after settlement'
        Assert-Equal $afterSettlement.Json.available ($before.Json.available + $before.Json.pending) 'Available balance after settlement'

        $payoutAmount = [Math]::Min([int64]10000, [int64]$afterSettlement.Json.available)
        Assert-True ($payoutAmount -gt 0) 'There must be available funds for the payout test.'
        $payoutBody = @{ merchant_id = 'merch_demo'; currency = 'INR'; amount = $payoutAmount; destination = 'bank_e2e_test' } | ConvertTo-Json -Compress
        $payout = Invoke-Api -Method POST -Path '/v1/payouts' -Body $payoutBody -Key 'e2e-payout-create' -ExpectedStatus @(201)
        Assert-Equal $payout.Json.status 'pending' 'Payout starts pending'
        $payoutRead = Invoke-Api -Method GET -Path "/v1/payouts/$($payout.Json.id)" -ExpectedStatus @(200)
        Assert-Equal $payoutRead.Json.id $payout.Json.id 'Payout retrieval'
        $payoutReplay = Invoke-Api -Method POST -Path '/v1/payouts' -Body $payoutBody -Key 'e2e-payout-create' -ExpectedStatus @(201)
        Assert-Equal $payoutReplay.Json.id $payout.Json.id 'Payout idempotency replay'
        $inTransit = Invoke-Api -Method GET -Path '/v1/balance?currency=INR' -ExpectedStatus @(200)
        Assert-Equal $inTransit.Json.in_transit $payoutAmount 'Payout reservation appears in transit'
        $paid = Invoke-Api -Method POST -Path "/v1/payouts/$($payout.Json.id)/mark_paid" -Body '{}' -Key 'e2e-payout-mark-paid' -ExpectedStatus @(200)
        Assert-Equal $paid.Json.status 'paid' 'Payout completion state'
        $finalBalance = Invoke-Api -Method GET -Path '/v1/balance?currency=INR' -ExpectedStatus @(200)
        Assert-Equal $finalBalance.Json.in_transit 0 'In-transit balance after payout completion'
        $journals = Invoke-Api -Method GET -Path '/v1/ledger/journals?currency=INR' -ExpectedStatus @(200)
        foreach ($journal in @($journals.Json.data)) {
            $debits = [int64]0; $credits = [int64]0
            foreach ($line in @($journal.lines)) { $debits += [int64]$line.debit; $credits += [int64]$line.credit }
            Assert-Equal $debits $credits ("Journal {0} must balance" -f $journal.id)
        }
        Assert-True (@($journals.Json.data).Count -ge 6) 'Expected multiple financial journal entries.'
        $script:State.MainRefund = $mainRefund
        $script:State.Settlement = $settlement.Json
        $script:State.Payout = $payout.Json
        $script:State.FinalBalance = $finalBalance.Json
    }

    # Test 13: Persisted records and cached idempotency response survive API restart.
    $null = Invoke-Stage -Name 'PostgreSQL persistence and idempotency across PayRail restart' -Action {
        Stop-LoggedProcess -Process $script:ApiProcess -Name 'PayRail API before restart'
        Start-PayRailProcess -LogSuffix 'restarted'
        $pi = Invoke-Api -Method GET -Path "/v1/payment_intents/$($script:State.MainPaymentIntent.id)" -ExpectedStatus @(200)
        Assert-Equal $pi.Json.status 'succeeded' 'PaymentIntent after PayRail restart'
        $capture = Invoke-Api -Method GET -Path "/v1/payment_intents/$($script:State.MainPaymentIntent.id)/capture" -ExpectedStatus @(200)
        Assert-Equal $capture.Json.amount 49900 'Capture after PayRail restart'
        $replay = Invoke-Api -Method POST -Path '/v1/payment_methods' -Body $script:State.IdempotencyBody -Key 'e2e-idempotency-method-01' -ExpectedStatus @(201)
        Assert-Equal $replay.Json.id $script:State.IdempotencyMethodID 'Cached response after PayRail restart'
        Assert-Equal $replay.Headers['Idempotency-Replayed'] 'true' 'Persistent replay header after restart'
    }

    # Test 14: Database-level integrity snapshots.
    $null = Invoke-Stage -Name 'PostgreSQL ledger and database integrity queries' -Action {
        $integritySQL = @'
SELECT COUNT(*) AS unbalanced_journals
FROM (
  SELECT je.id
  FROM ledger_journal_entries je
  JOIN ledger_postings p ON p.journal_entry_id = je.id
  GROUP BY je.id
  HAVING SUM(p.debit) <> SUM(p.credit)
) q;
'@
        $integritySQL = $integritySQL.Trim()
        $unbalanced = Invoke-DbQuery -Database $script:DatabaseName -SQL $integritySQL -Name 'unbalanced-journals' -Scalar
        Assert-Equal $unbalanced 0 'PostgreSQL reports one or more unbalanced journals.'

        $snapshotSQL = @'
SELECT 'payment_intents' AS table_name, COUNT(*) FROM payment_intents
UNION ALL SELECT 'payment_attempts', COUNT(*) FROM payment_attempts
UNION ALL SELECT 'captures', COUNT(*) FROM captures
UNION ALL SELECT 'refunds', COUNT(*) FROM refunds
UNION ALL SELECT 'ledger_journal_entries', COUNT(*) FROM ledger_journal_entries
UNION ALL SELECT 'ledger_postings', COUNT(*) FROM ledger_postings
UNION ALL SELECT 'outbox_events', COUNT(*) FROM outbox_events
UNION ALL SELECT 'webhook_deliveries', COUNT(*) FROM webhook_deliveries
UNION ALL SELECT 'idempotency_records', COUNT(*) FROM idempotency_records
ORDER BY 1;
'@
        $snapshotSQL = $snapshotSQL.Trim()
        $snapshot = Invoke-DbQuery -Database $script:DatabaseName -SQL $snapshotSQL -Name 'row-counts'
        $snapshot | Out-File -LiteralPath (Join-Path $script:ResultDir 'database-row-counts.txt') -Encoding UTF8
        $script:State.DBIntegrity = 'unbalanced journals = 0'
    }

    # Capture operational metrics before load tests.
    $metricsResponse = Invoke-HttpRequest -Method GET -Uri ($script:ApiBase + '/metrics')
    Assert-Equal $metricsResponse.StatusCode 200 'Metrics endpoint status'
    $metricsResponse.Body | Out-File -LiteralPath (Join-Path $script:ResultDir 'metrics.txt') -Encoding UTF8
    Add-Check -Name 'Prometheus metrics endpoint' -Status PASS -Details 'Captured metrics.txt'

    if (-not $SkipBenchmarks) {
        $null = Invoke-Stage -Name 'Disable webhook destinations to isolate API load benchmark' -Action {
            if ($script:State.GoodEndpoint) {
                $null = Invoke-Api -Method POST -Path "/v1/webhook_endpoints/$($script:State.GoodEndpoint)/disable" -Body '{}' -Key 'e2e-disable-good-hook-before-benchmark' -ExpectedStatus @(200)
            }
            if ($script:State.BadEndpoint) {
                $null = Invoke-Api -Method POST -Path "/v1/webhook_endpoints/$($script:State.BadEndpoint)/disable" -Body '{}' -Key 'e2e-disable-bad-hook-before-benchmark' -ExpectedStatus @(200)
            }
        }
        foreach ($concurrency in $BenchmarkConcurrency) {
            $repeatResults = New-Object 'System.Collections.ArrayList'

            for ($repetition = 1; $repetition -le $BenchmarkRepetitions; $repetition++) {
                $warmupReportPath = Join-Path $script:ResultDir ("benchmarks\concurrency-{0}-repeat-{1}-warmup.json" -f $concurrency, $repetition)
                $measurementReportPath = Join-Path $script:ResultDir ("benchmarks\concurrency-{0}-repeat-{1}-measurement.json" -f $concurrency, $repetition)
                New-Item -ItemType Directory -Force -Path (Split-Path $warmupReportPath -Parent) | Out-Null

                # Warm-up is a separate load-test process. Drain its outbox
                # before measurement so asynchronous warm-up work cannot
                # overlap and contaminate the measured phase.
                $warmupLog = Join-Path $script:ResultDir ("loadtest-{0}-repeat-{1}-warmup.log" -f $concurrency, $repetition)
                $warmupOK = Invoke-NativeCommand -Name "HTTP warm-up process concurrency $concurrency repetition $repetition" -Executable $loadtestExe `
                    -Arguments @('-base-url', $script:ApiBase, '-duration', ("{0}s" -f $BenchmarkWarmupSeconds), '-concurrency', [string]$concurrency, '-amount', '49900', '-currency', 'INR', '-json', $warmupReportPath) `
                    -OutputFile $warmupLog -AllowFailure
                $warmupReport = $null
                $warmupReportValid = $false
                $warmupPassed = $false
                if (Test-Path $warmupReportPath) {
                    try {
                        $warmupReport = Get-Content -LiteralPath $warmupReportPath -Raw | ConvertFrom-Json
                        if ($null -ne $warmupReport -and $null -ne $warmupReport.successful_payments -and $null -ne $warmupReport.failed_payments) {
                            $warmupReportValid = $true
                            Add-Check -Name "Warm-up report generated at concurrency $concurrency repetition $repetition" -Status PASS -Details ("{0} successful; {1} failed; measured {2}s; drain {3}s" -f $warmupReport.successful_payments, $warmupReport.failed_payments, $warmupReport.actual_duration_seconds, $warmupReport.drain_duration_seconds)
                        }
                        else {
                            Add-Check -Name "Warm-up report generated at concurrency $concurrency repetition $repetition" -Status FAIL -Details 'Warm-up JSON is missing required payment counts.'
                        }
                    }
                    catch {
                        Add-Check -Name "Warm-up report generated at concurrency $concurrency repetition $repetition" -Status FAIL -Details ("Warm-up report could not be parsed: {0}" -f $_.Exception.Message)
                    }
                }
                else {
                    Add-Check -Name "Warm-up report generated at concurrency $concurrency repetition $repetition" -Status FAIL -Details 'The warm-up process did not create its JSON report.'
                }
                if ($warmupReportValid -and $warmupOK -and [uint64]$warmupReport.failed_payments -eq 0 -and [int]$warmupReport.successful_payments -gt 0) {
                    $warmupPassed = $true
                    Add-Check -Name "Warm-up completed without failed payments at concurrency $concurrency repetition $repetition" -Status PASS
                }
                else {
                    $warmupDetails = if ($warmupReportValid) { "Process success: $warmupOK; successful: $($warmupReport.successful_payments); failed: $($warmupReport.failed_payments)" } else { "Process success: $warmupOK; report valid: False" }
                    Add-Check -Name "Warm-up completed without failed payments at concurrency $concurrency repetition $repetition" -Status FAIL -Details $warmupDetails
                }

                $warmupDrainPassed = $false
                if ($warmupPassed) {
                    $warmupDrainPassed = Invoke-Stage -Name "Warm-up outbox drained before measurement at concurrency $concurrency repetition $repetition" -Action {
                        $warmupBacklog = Wait-ForOutboxDrain -TimeoutSeconds 90
                        $warmupBacklog | Out-File -LiteralPath (Join-Path $script:ResultDir ("outbox-warmup-{0}-repeat-{1}.txt" -f $concurrency, $repetition)) -Encoding UTF8
                        Assert-Equal $warmupBacklog 0 'Warm-up outbox backlog before measurement.'
                    }
                }
                else {
                    Add-Check -Name "Warm-up outbox drained before measurement at concurrency $concurrency repetition $repetition" -Status FAIL -Details 'Skipped because the warm-up phase did not pass.'
                }

                $benchOK = $false
                $report = $null
                $reportValid = $false
                if ($warmupPassed -and $warmupDrainPassed) {
                    $benchLog = Join-Path $script:ResultDir ("loadtest-{0}-repeat-{1}-measurement.log" -f $concurrency, $repetition)
                    $benchOK = Invoke-NativeCommand -Name "HTTP measurement process concurrency $concurrency repetition $repetition" -Executable $loadtestExe `
                        -Arguments @('-base-url', $script:ApiBase, '-duration', ("{0}s" -f $BenchmarkDurationSeconds), '-concurrency', [string]$concurrency, '-amount', '49900', '-currency', 'INR', '-json', $measurementReportPath) `
                        -OutputFile $benchLog -AllowFailure
                    if (Test-Path $measurementReportPath) {
                        try {
                            $report = Get-Content -LiteralPath $measurementReportPath -Raw | ConvertFrom-Json
                            if ($null -ne $report -and $null -ne $report.successful_payments -and $null -ne $report.failed_payments -and $null -ne $report.p50_ms -and $null -ne $report.p95_ms -and $null -ne $report.p99_ms) {
                                $reportValid = $true
                                Add-Check -Name "Measurement report generated at concurrency $concurrency repetition $repetition" -Status PASS -Details ("{0} successful; {1} failed; measured {2}s; drain {3}s" -f $report.successful_payments, $report.failed_payments, $report.actual_duration_seconds, $report.drain_duration_seconds)
                            }
                            else {
                                Add-Check -Name "Measurement report generated at concurrency $concurrency repetition $repetition" -Status FAIL -Details 'Measurement JSON is missing required latency or payment-count fields.'
                            }
                        }
                        catch {
                            Add-Check -Name "Measurement report generated at concurrency $concurrency repetition $repetition" -Status FAIL -Details ("Measurement report could not be parsed: {0}" -f $_.Exception.Message)
                        }
                    }
                    else {
                        Add-Check -Name "Measurement report generated at concurrency $concurrency repetition $repetition" -Status FAIL -Details 'The measurement process did not create its JSON report.'
                    }
                }
                else {
                    Add-Check -Name "Measurement report generated at concurrency $concurrency repetition $repetition" -Status FAIL -Details 'Measurement skipped because warm-up or its outbox drain failed.'
                }

                $repeatPassed = $false
                if ($reportValid) {
                    $repeatPassed = $warmupPassed -and $warmupDrainPassed -and $benchOK -and [uint64]$report.failed_payments -eq 0 -and [int]$report.successful_payments -gt 0
                }
                if ($repeatPassed) {
                    Add-Check -Name "Benchmark repetition $repetition has zero failures at concurrency $concurrency" -Status PASS
                }
                else {
                    $measureDetails = if ($reportValid) { "Process success: $benchOK; measurement successes: $($report.successful_payments); measurement failures: $($report.failed_payments)" } else { 'Measurement report valid: False' }
                    Add-Check -Name "Benchmark repetition $repetition has zero failures at concurrency $concurrency" -Status FAIL -Details ("Warm-up passed: {0}; warm-up outbox drained: {1}; {2}" -f $warmupPassed, $warmupDrainPassed, $measureDetails)
                }

                [void]$repeatResults.Add([pscustomobject]@{
                    repetition = $repetition
                    warmup_report_valid = $warmupReportValid
                    warmup_process_success = $warmupOK
                    warmup_passed = $warmupPassed
                    warmup_outbox_drained = $warmupDrainPassed
                    warmup_report = $warmupReport
                    report_valid = $reportValid
                    process_success = $benchOK
                    passed = $repeatPassed
                    report = $report
                })
            }

            $validReports = @()
            $throughputs = @()
            $p50Values = @()
            $p95Values = @()
            $p99Values = @()
            $createP99Values = @()
            $confirmP99Values = @()
            $drainValues = @()
            $successfulTotal = [int64]0
            $failedTotal = [int64]0
            $warmupSuccessfulTotal = [int64]0
            $warmupFailedTotal = [int64]0
            foreach ($entry in $repeatResults) {
                if ($entry.warmup_report_valid) {
                    $warmupSuccessfulTotal += [int64]$entry.warmup_report.successful_payments
                    $warmupFailedTotal += [int64]$entry.warmup_report.failed_payments
                }
                if ($entry.report_valid) {
                    $r = $entry.report
                    $validReports += $r
                    $throughputs += [double]$r.payments_per_second
                    $p50Values += [double]$r.p50_ms
                    $p95Values += [double]$r.p95_ms
                    $p99Values += [double]$r.p99_ms
                    $createP99Values += [double]$r.create_p99_ms
                    $confirmP99Values += [double]$r.confirm_p99_ms
                    $drainValues += [double]$r.drain_duration_seconds
                    $successfulTotal += [int64]$r.successful_payments
                    $failedTotal += [int64]$r.failed_payments
                }
            }

            $medianThroughput = $null
            $medianP50 = $null
            $medianP95 = $null
            $medianP99 = $null
            $medianCreateP99 = $null
            $medianConfirmP99 = $null
            $medianDrain = $null
            $p99Min = $null
            $p99Max = $null
            if ($validReports.Count -gt 0) {
                $medianThroughput = Get-Median -Values ([double[]]$throughputs)
                $medianP50 = Get-Median -Values ([double[]]$p50Values)
                $medianP95 = Get-Median -Values ([double[]]$p95Values)
                $medianP99 = Get-Median -Values ([double[]]$p99Values)
                $medianCreateP99 = Get-Median -Values ([double[]]$createP99Values)
                $medianConfirmP99 = Get-Median -Values ([double[]]$confirmP99Values)
                $medianDrain = Get-Median -Values ([double[]]$drainValues)
                $p99Min = [double](($p99Values | Measure-Object -Minimum).Minimum)
                $p99Max = [double](($p99Values | Measure-Object -Maximum).Maximum)
            }

            $perRun = @()
            foreach ($entry in $repeatResults) {
                if ($entry.report_valid) {
                    $r = $entry.report
                    $warmupPaymentCount = if ($entry.warmup_report_valid) { $entry.warmup_report.successful_payments } else { 0 }
                    $warmupFailureCount = if ($entry.warmup_report_valid) { $entry.warmup_report.failed_payments } else { 'unknown' }
                    $perRun += [pscustomobject]@{
                        repetition = $entry.repetition
                        run_id = $r.run_id
                        warmup_successful_payments = $warmupPaymentCount
                        warmup_failed_payments = $warmupFailureCount
                        warmup_outbox_drained = $entry.warmup_outbox_drained
                        successful_payments = $r.successful_payments
                        failed_payments = $r.failed_payments
                        payments_per_second = $r.payments_per_second
                        p50_ms = $r.p50_ms
                        p95_ms = $r.p95_ms
                        p99_ms = $r.p99_ms
                        create_p99_ms = $r.create_p99_ms
                        confirm_p99_ms = $r.confirm_p99_ms
                        drain_duration_seconds = $r.drain_duration_seconds
                        passed = $entry.passed
                    }
                }
            }

            $benchmarkSummary = [pscustomobject]@{
                concurrency = $concurrency
                repetitions_requested = $BenchmarkRepetitions
                repetitions_valid = $validReports.Count
                repetitions_passed = @($repeatResults | Where-Object { $_.passed }).Count
                warmup_seconds = $BenchmarkWarmupSeconds
                measurement_seconds = $BenchmarkDurationSeconds
                warmup_successful_payments_total = $warmupSuccessfulTotal
                warmup_failed_payments_total = $warmupFailedTotal
                successful_payments_total = $successfulTotal
                failed_payments_total = $failedTotal
                median_payments_per_second = $medianThroughput
                median_p50_ms = $medianP50
                median_p95_ms = $medianP95
                median_p99_ms = $medianP99
                median_create_p99_ms = $medianCreateP99
                median_confirm_p99_ms = $medianConfirmP99
                median_drain_seconds = $medianDrain
                p99_min_ms = $p99Min
                p99_max_ms = $p99Max
                runs = $perRun
            }
            [void]$script:BenchmarkSummaries.Add($benchmarkSummary)

            if (@($repeatResults | Where-Object { $_.passed }).Count -eq $BenchmarkRepetitions -and $validReports.Count -eq $BenchmarkRepetitions) {
                Add-Check -Name "Benchmark repetitions completed with zero failures at concurrency $concurrency" -Status PASS -Details ("{0} repetitions; median {1} payments/sec; median P99 {2} ms (range {3}-{4} ms); median drain {5}s" -f $BenchmarkRepetitions, [Math]::Round($medianThroughput, 2), [Math]::Round($medianP99, 2), [Math]::Round($p99Min, 2), [Math]::Round($p99Max, 2), [Math]::Round($medianDrain, 3))
            }
            else {
                Add-Check -Name "Benchmark repetitions completed with zero failures at concurrency $concurrency" -Status FAIL -Details ("{0}/{1} repetitions passed; valid measurement reports: {2}" -f @($repeatResults | Where-Object { $_.passed }).Count, $BenchmarkRepetitions, $validReports.Count)
            }
        }

        $benchmarkSummaryPath = Join-Path $script:ResultDir 'benchmark-summary.json'
        $benchmarkSummaryJson = ConvertTo-Json -InputObject (Get-BenchmarkSummarySnapshot) -Depth 20
        [System.IO.File]::WriteAllText($benchmarkSummaryPath, $benchmarkSummaryJson, [System.Text.Encoding]::UTF8)
        $benchmarkCSVPath = Join-Path $script:ResultDir 'benchmark-summary.csv'
        $benchmarkCSV = $script:BenchmarkSummaries | Select-Object concurrency, repetitions_requested, repetitions_passed, successful_payments_total, failed_payments_total, median_payments_per_second, median_p50_ms, median_p95_ms, median_p99_ms, median_create_p99_ms, median_confirm_p99_ms, median_drain_seconds, p99_min_ms, p99_max_ms | ConvertTo-Csv -NoTypeInformation
        [System.IO.File]::WriteAllLines($benchmarkCSVPath, [string[]]$benchmarkCSV, [System.Text.Encoding]::UTF8)
    }
    else {
        Add-Check -Name 'HTTP load-test sweep' -Status SKIP -Details 'Skipped by -SkipBenchmarks.'
    }

    # Allow the transactional outbox dispatcher to catch up with the load-test
    # event burst before terminating PayRail. A non-empty backlog is a failure.
    $null = Invoke-Stage -Name 'Outbox pending/processing count reaches zero' -Action {
        $backlog = Wait-ForOutboxDrain -TimeoutSeconds 90
        $backlog | Out-File -LiteralPath (Join-Path $script:ResultDir 'outbox-backlog-final.txt') -Encoding UTF8
        Assert-Equal $backlog 0 'Transactional outbox backlog after drain window'
    }

    # Processing operations should have either completed or have been surfaced
    # by the reconciliation retry policy before the run is considered healthy.
    $null = Invoke-Stage -Name 'No PaymentIntents remain in processing after load testing' -Action {
        $processingSQL = "SELECT COUNT(*) FROM payment_intents WHERE status='processing';"
        $processingCount = Invoke-DbQuery -Database $script:DatabaseName -SQL $processingSQL -Name 'processing-payment-intents-after-load' -Scalar
        Assert-Equal $processingCount 0 'Processing PaymentIntents remain after benchmark and drain.'
    }

    # Refund reservations are also reconciled through durable claims. All
    # response-loss cases in this suite should have completed before shutdown.
    $null = Invoke-Stage -Name 'No pending refunds remain after reconciliation and drain' -Action {
        $pendingRefundSQL = "SELECT COUNT(*) FROM refunds WHERE status='pending';"
        $pendingRefundCount = Invoke-DbQuery -Database $script:DatabaseName -SQL $pendingRefundSQL -Name 'pending-refunds-after-load' -Scalar
        Assert-Equal $pendingRefundCount 0 'Pending refunds remain after reconciliation and drain.'
    }

    # A passing HTTP response and balanced ledger are not enough if the worker
    # repeatedly logs failed attempts. Check the structured service logs too.
    $null = Invoke-Stage -Name 'No unexpected reconciliation worker errors' -Action {
        $logPaths = @(
            (Join-Path $script:ResultDir 'payrail-initial.stdout.log'),
            (Join-Path $script:ResultDir 'payrail-restarted.stdout.log')
        ) | Where-Object { Test-Path -LiteralPath $_ }
        $logPaths = @($logPaths)
        $reconciliationErrors = @()
        if ($logPaths.Count -gt 0) {
            $reconciliationErrors = @(Select-String -Path $logPaths -Pattern '"msg"\s*:\s*"reconciliation pass failed"' -ErrorAction SilentlyContinue)
        }
        if ($reconciliationErrors.Count -gt 0) {
            $details = ($reconciliationErrors | ForEach-Object { $_.Line }) -join "`n"
            throw "PayRail logged $($reconciliationErrors.Count) reconciliation worker errors:`n$details"
        }
    }

    # Re-check the financial invariant after load-test traffic has added more captures.
    $null = Invoke-Stage -Name 'Ledger remains balanced after load testing' -Action {
        $finalSQL = 'SELECT COUNT(*) FROM (SELECT je.id FROM ledger_journal_entries je JOIN ledger_postings p ON p.journal_entry_id=je.id GROUP BY je.id HAVING SUM(p.debit) <> SUM(p.credit)) q;'
        $finalUnbalanced = Invoke-DbQuery -Database $script:DatabaseName -SQL $finalSQL -Name 'unbalanced-journals-after-load' -Scalar
        Assert-Equal $finalUnbalanced 0 'Load-test activity introduced an unbalanced journal.'
    }

    # Re-capture metrics after the benchmark workload.
    $metricsResponse = Invoke-HttpRequest -Method GET -Uri ($script:ApiBase + '/metrics')
    $metricsResponse.Body | Out-File -LiteralPath (Join-Path $script:ResultDir 'metrics-final.txt') -Encoding UTF8
    Add-Check -Name 'Final metrics snapshot' -Status PASS

    # Database inspection: safe, synthetic data only; never export webhook signing secrets.
    $inspectionSQL = @'
SELECT id, customer_id, amount, amount_received, amount_refunded, amount_refund_pending, status, version, reconcile_after, reconciliation_failures, reconciliation_locked_by, reconciliation_locked_until
FROM payment_intents ORDER BY created_at DESC LIMIT 50;
SELECT id, payment_intent_id, processor_capture_id, amount, captured_at FROM captures ORDER BY captured_at DESC LIMIT 50;
SELECT id, payment_intent_id, status, reconcile_after, reconciliation_failures, reconciliation_locked_by, reconciliation_locked_until
FROM refunds ORDER BY created_at DESC LIMIT 50;
SELECT id, status, pending_capture_amount, reconcile_after, reconciliation_failures, reconciliation_locked_by, reconciliation_locked_until
FROM payment_intents WHERE status='processing' ORDER BY reconcile_after, id;
SELECT event_type, status, COUNT(*) FROM outbox_events GROUP BY event_type, status ORDER BY event_type, status;
SELECT event_type, status, COUNT(*) FROM webhook_deliveries GROUP BY event_type, status ORDER BY event_type, status;
SELECT reference_type, COUNT(*) FROM ledger_journal_entries GROUP BY reference_type ORDER BY reference_type;
SELECT je.id, je.reference_type, SUM(p.debit) AS debits, SUM(p.credit) AS credits
FROM ledger_journal_entries je JOIN ledger_postings p ON p.journal_entry_id=je.id
GROUP BY je.id, je.reference_type ORDER BY je.created_at DESC LIMIT 50;
SELECT COUNT(*) AS unbalanced_journals FROM (
 SELECT je.id FROM ledger_journal_entries je JOIN ledger_postings p ON p.journal_entry_id=je.id
 GROUP BY je.id HAVING SUM(p.debit) <> SUM(p.credit)
) q;
'@
    $inspectionSQL = $inspectionSQL.Trim()
    $null = Invoke-DbQuery -Database $script:DatabaseName -SQL $inspectionSQL -Name 'inspection' -AllowFailure

    $environment = @(
        "Run: $script:RunStamp",
        "OS: $([Environment]::OSVersion.VersionString)",
        "PowerShell: $($PSVersionTable.PSVersion)",
        "Go: $script:GoVersion",
        "Go race toolchain: $script:RaceToolchainSummary",
        "Docker: $script:DockerVersion",
        "API base: $script:ApiBase",
        "E2E database: $script:DatabaseName",
        "Integration database: $script:IntegrationDatabaseName",
        'Database password: [not recorded]',
        'Webhook signing secrets: [redacted from API transcript]'
    )
    $environment | Out-File -LiteralPath (Join-Path $script:ResultDir 'environment.txt') -Encoding UTF8
}
catch {
    $script:FatalError = ($_ | Out-String).Trim()
    Add-Check -Name 'E2E runner fatal error' -Status FAIL -Details $script:FatalError
    Write-RunLog "FATAL: $script:FatalError"
}
finally {
    Stop-LoggedProcess -Process $script:ApiProcess -Name 'PayRail API'
    Stop-LoggedProcess -Process $script:GoodReceiverProcess -Name 'healthy webhook receiver'
    Stop-LoggedProcess -Process $script:BadReceiverProcess -Name 'replayed webhook receiver'

    if ($DropTestDatabases -and $script:DatabaseName -and (Get-Command docker -ErrorAction SilentlyContinue)) {
        Write-RunLog 'Dropping the two uniquely named test databases as requested.'
        try {
            & docker compose exec -T postgres dropdb -U payrail --if-exists $script:DatabaseName 2>&1 |
                Out-File -LiteralPath (Join-Path $script:ResultDir 'db-drop-e2e.log') -Encoding UTF8
            & docker compose exec -T postgres dropdb -U payrail --if-exists $script:IntegrationDatabaseName 2>&1 |
                Out-File -LiteralPath (Join-Path $script:ResultDir 'db-drop-integration.log') -Encoding UTF8
        } catch { Write-RunLog "Database cleanup warning: $($_.Exception.Message)" }
    }
    if ($StopPostgresWhenDone -and (Get-Command docker -ErrorAction SilentlyContinue)) {
        try {
            & docker compose stop postgres 2>&1 |
                Out-File -LiteralPath (Join-Path $script:ResultDir 'docker-postgres-stop.log') -Encoding UTF8
        } catch { Write-RunLog "PostgreSQL stop warning: $($_.Exception.Message)" }
    }
    if ($null -ne $script:HttpClient) { $script:HttpClient.Dispose() }

    try {
        Write-SummaryFiles
    }
    catch {
        $summaryError = ($_ | Out-String).Trim()
        Write-RunLog "ERROR: Could not write the normal summary files: $summaryError"
        if ($script:FatalError) {
            $script:FatalError += "`r`nSummary generation also failed: $summaryError"
        }
        else {
            $script:FatalError = "Summary generation failed: $summaryError"
        }
        # Best-effort fallback summary. This deliberately avoids generic-list
        # pipeline conversion so the archive can still be produced.
        try {
            $fallbackChecks = Get-CheckSnapshot
            $fallbackSummary = [ordered]@{
                project = 'PayRail'
                script_version = '2.0'
                started_at = $script:RunStarted.ToString('o')
                completed_at = (Get-Date).ToUniversalTime().ToString('o')
                result = 'FAIL_OR_PARTIAL'
                api_base = $script:ApiBase
                test_database = $script:DatabaseName
                integration_test_database = $script:IntegrationDatabaseName
                race_toolchain = $script:RaceToolchainSummary
                benchmark_configuration = [ordered]@{
                    warmup_seconds = $BenchmarkWarmupSeconds
                    measurement_seconds = $BenchmarkDurationSeconds
                    repetitions = $BenchmarkRepetitions
                    concurrency = @($BenchmarkConcurrency)
                }
                benchmark_summaries = (Get-BenchmarkSummarySnapshot)
                checks = $fallbackChecks
                fatal_error = $script:FatalError
            }
            $fallbackJson = ConvertTo-Json -InputObject $fallbackSummary -Depth 30
            [System.IO.File]::WriteAllText(
                (Join-Path $script:ResultDir 'summary-fallback.json'),
                $fallbackJson,
                [System.Text.Encoding]::UTF8
            )
        }
        catch {
            Write-RunLog "ERROR: Fallback summary also failed: $($_.Exception.Message)"
        }
    }

    $testZip = Join-Path $script:ArtifactRoot ("PayRail-E2E-Results-{0}.zip" -f $script:RunStamp)
    try {
        if (Test-Path $testZip) { Remove-Item -LiteralPath $testZip -Force }
        Compress-Archive -Path (Join-Path $script:ResultDir '*') `
            -DestinationPath $testZip -CompressionLevel Optimal
    }
    catch {
        Write-RunLog "ERROR: Could not create results ZIP: $($_.Exception.Message)"
        $script:FatalError = "Results ZIP generation failed: $($_.Exception.Message)"
    }

    Write-Host ''
    Write-Host '============================================================' -ForegroundColor Cyan
    Write-Host 'PayRail automated test run finished.' -ForegroundColor Cyan
    Write-Host ("Results folder: {0}" -f $script:ResultDir)
    Write-Host ("Results ZIP:    {0}" -f $testZip) -ForegroundColor Green
    if ($script:DatabaseName -and -not $DropTestDatabases) {
        Write-Host ("Test DB retained: {0}" -f $script:DatabaseName)
        Write-Host ("Inspect with: docker compose exec postgres psql -U payrail -d {0}" -f $script:DatabaseName)
    }
    $failed = 0
    $passed = 0
    $skipped = 0
    $finalChecks = Get-CheckSnapshot
    for ($i = 0; $i -lt $finalChecks.Count; $i++) {
        $check = $finalChecks[$i]
        switch ($check.status) {
            'FAIL' { $failed++ }
            'PASS' { $passed++ }
            'SKIP' { $skipped++ }
        }
    }
    Write-Host ("Checks: {0} passed, {1} failed, {2} skipped" -f $passed, $failed, $skipped)
    if ($script:FatalError -or $failed -gt 0) {
        Write-Host 'Some checks failed. Upload the results ZIP so the logs can be inspected.' -ForegroundColor Yellow
        exit 1
    }
    Write-Host 'All non-skipped checks passed.' -ForegroundColor Green
}
