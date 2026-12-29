param(
    [Parameter(Mandatory)][ValidateSet('Build', 'Attach')][string]$Mode,
    [Parameter(Mandatory)][string]$Image
)
$ErrorActionPreference = 'Stop'
$Image = [IO.Path]::GetFullPath($Image)

function Mount-GoImage([bool]$newImage) {
    if (Test-Path 'W:\') { throw 'Dependency image drive W is already occupied' }
    if ($newImage) {
        $create = Join-Path $env:RUNNER_TEMP 'create-go-disk.txt'
        Set-Content $create "create vdisk file=`"$Image`" maximum=12288 type=expandable" -Encoding ascii
        diskpart /s $create
        if ($LASTEXITCODE -ne 0 -or !(Test-Path $Image)) { throw 'Could not create empty VHDX' }
    }

    $disk = Mount-DiskImage -ImagePath $Image -Access ReadWrite -NoDriveLetter -PassThru | Get-Disk
    if ($disk.IsBoot -or $disk.IsSystem) { throw 'Unexpected system disk' }
    if ($newImage) {
        if ($disk.PartitionStyle -ne 'RAW') { throw 'Expected an empty image' }
        $disk | Initialize-Disk -PartitionStyle GPT
        $partition = New-Partition -DiskNumber $disk.Number -UseMaximumSize -DriveLetter W
        $partition | Format-Volume -FileSystem NTFS -NewFileSystemLabel 'FlyctlGo' -Confirm:$false | Out-Null
    } else {
        $partition = @(Get-Partition -DiskNumber $disk.Number | Where-Object Type -eq 'Basic')
        if ($partition.Count -ne 1) { throw 'Expected one data partition' }
        $partition[0] | Set-Partition -NewDriveLetter W
        if ((Get-Volume -DriveLetter W).FileSystemLabel -ne 'FlyctlGo') { throw 'Unexpected image label' }
    }
}

if ($Mode -eq 'Build') {
    $sourceGo = go env GOROOT
    if ($LASTEXITCODE -ne 0) { throw 'Cannot identify the Go toolchain' }
}
$env:GOROOT = 'W:\toolchain'
$env:Path = "$env:GOROOT\bin;$env:Path"
$env:GOMODCACHE = 'W:\GOMODCACHE'
$env:GOCACHE = 'W:\GOCACHE'

function Test-GoImage {
    foreach ($path in @($env:GOMODCACHE, $env:GOCACHE)) {
        if ($Mode -eq 'Build' -and !(Test-Path $path)) { New-Item $path -ItemType Directory | Out-Null }
        if (!(Test-Path $path -PathType Container)) { throw "Missing image directory $path" }
    }
    & "$env:GOROOT\bin\go.exe" version
    if ($LASTEXITCODE -ne 0) { throw 'Image toolchain failed' }
}

if ($Mode -eq 'Attach') {
    Mount-GoImage $false
    Test-GoImage
    "GOROOT=$env:GOROOT" >> $env:GITHUB_ENV
    "GOCACHE=$env:GOCACHE" >> $env:GITHUB_ENV
    "GOMODCACHE=$env:GOMODCACHE" >> $env:GITHUB_ENV
    "$env:GOROOT\bin" >> $env:GITHUB_PATH
    return
}

function Get-ImageFreeSpace {
    $free = (Get-Volume -DriveLetter W).SizeRemaining
    if ($null -eq $free) { throw 'Cannot determine free space on W:' }
    Write-Host "$free bytes free on W:"
    return $free
}

# Allow room for the refresh and leave at least 2 GiB for each test shard.
# Only the runner's disposable seed can be replaced, at most once.
$shardSpace = 2GB
$compileLog = Join-Path $env:RUNNER_TEMP 'go-list.stderr'
foreach ($newImage in $false, $true) {
    if (!$newImage -and !(Test-Path $Image)) { continue }
    Mount-GoImage $newImage
    try {
        $free = Get-ImageFreeSpace
        if ($newImage -or $free -ge ($shardSpace + 1GB)) {
            robocopy $sourceGo 'W:\toolchain' /MIR /NFL /NDL /NJH /NJS /NP
            if ($LASTEXITCODE -ge 8) { throw 'Could not copy the Go toolchain' }
            Test-GoImage
            go list -deps -test -export ./... > $null 2> $compileLog
            $failed = $LASTEXITCODE -ne 0
            $diagnostics = Get-Content -LiteralPath $compileLog
            $diagnostics
            $free = Get-ImageFreeSpace
            if ($failed) {
                $diskFull = $diagnostics -match 'W:\\(GOCACHE|GOMODCACHE)\\.*There is not enough space on the disk\.'
                if ($newImage -or !$diskFull) { throw 'Baseline compilation failed' }
            } elseif ($free -ge $shardSpace) {
                return
            } elseif ($newImage) {
                throw "Fresh dependency disk has only $free bytes free for tests"
            }
        }
    } finally {
        Dismount-DiskImage -ImagePath $Image
    }
    if ($Image -ne (Join-Path $env:RUNNER_TEMP 'flyctl-go.vhdx')) {
        throw "Refusing to replace a seed outside the runner's temporary image path"
    }
    Write-Host 'Rebuilding Windows dependency disk from scratch'
    Remove-Item -LiteralPath $Image
}
