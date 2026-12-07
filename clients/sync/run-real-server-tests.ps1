$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $true

$repo = (Resolve-Path (Join-Path $PSScriptRoot '../..')).Path
$id = 'pd-m4-' + [Guid]::NewGuid().ToString('N')
$systemVolume = "$id-system"
$dataVolume = "$id-data"
$image = "$id-image"
$config = Join-Path $repo 'deployment/server.yaml'
$output = Join-Path $repo 'build'
New-Item -ItemType Directory -Force -Path $output | Out-Null
$caPath = Join-Path $output "$id-ca.pem"
$env:PERSONAL_DRIVE_ACCEPTANCE_PASSWORD = [Convert]::ToHexString([System.Security.Cryptography.RandomNumberGenerator]::GetBytes(20))

function Wait-ForDocker {
    $probe = Start-Process -FilePath 'docker' -ArgumentList @('info', '--format', '{{.ServerVersion}}') -WindowStyle Hidden -PassThru
    if (-not $probe.WaitForExit(10000)) {
        $probe.Kill()
        throw 'Docker Engine did not respond within ten seconds.'
    }
    if ($probe.ExitCode -ne 0) { throw 'Docker Engine is unavailable.' }
}

$fixtureStarted = $false
$imageBuilt = $false
try {
    Wait-ForDocker
    docker build --tag $image (Join-Path $repo 'server')
    $imageBuilt = $true
    $fixtureStarted = $true
    docker volume create $systemVolume | Out-Null
    docker volume create $dataVolume | Out-Null
    docker run --rm --mount "type=volume,source=$dataVolume,target=/data" golang:1.26-alpine sh -eu -c 'mkdir -p /data/shared/acceptance; chown 65532:65532 /data /data/shared /data/shared/acceptance'

    $mounts = @(
        '--mount', "type=bind,source=$config,target=/config/server.yaml,readonly"
        '--mount', "type=volume,source=$systemVolume,target=/system"
        '--mount', "type=volume,source=$dataVolume,target=/data"
    )
    $env:PERSONAL_DRIVE_ACCEPTANCE_PASSWORD | docker run --rm -i @mounts $image /config/server.yaml create-admin admin | Out-Null
    docker run --rm @mounts $image /config/server.yaml export-ca | Set-Content -LiteralPath $caPath -Encoding ascii
    docker run --detach --name $id --publish '127.0.0.1::8443' @mounts $image /config/server.yaml | Out-Null
    $address = docker port $id '8443/tcp' | Select-Object -First 1
    if ($address -notmatch '^127\.0\.0\.1:(\d+)$') { throw 'Unexpected Docker port mapping.' }
    $env:PERSONAL_DRIVE_ACCEPTANCE_URL = "https://127.0.0.1:$($Matches[1])"
    $env:PERSONAL_DRIVE_ACCEPTANCE_CA = $caPath

    $ready = $false
    for ($i = 0; $i -lt 20; $i++) {
        $PSNativeCommandUseErrorActionPreference = $false
        try {
            curl.exe --silent --fail --cacert $caPath --max-time 2 "$env:PERSONAL_DRIVE_ACCEPTANCE_URL/healthz" | Out-Null
            $ready = $LASTEXITCODE -eq 0
        }
        finally { $PSNativeCommandUseErrorActionPreference = $true }
        if ($ready) { break }
        Start-Sleep -Milliseconds 500
    }
    if (-not $ready) { throw 'The acceptance server did not become ready over verified TLS.' }

    dotnet test (Join-Path $PSScriptRoot 'PersonalDrive.Sync.Tests/PersonalDrive.Sync.Tests.csproj') -c Release --filter TestCategory=RealServer --results-directory (Join-Path $output "$id-results")
}
finally {
    $PSNativeCommandUseErrorActionPreference = $false
    if ($fixtureStarted) {
        docker rm -f $id 2>$null | Out-Null
        docker volume rm $systemVolume $dataVolume 2>$null | Out-Null
    }
    if ($imageBuilt) { docker image rm $image 2>$null | Out-Null }
    if (Test-Path -LiteralPath $caPath) { Remove-Item -LiteralPath $caPath }
    Remove-Item Env:PERSONAL_DRIVE_ACCEPTANCE_PASSWORD,Env:PERSONAL_DRIVE_ACCEPTANCE_URL,Env:PERSONAL_DRIVE_ACCEPTANCE_CA -ErrorAction SilentlyContinue
}
