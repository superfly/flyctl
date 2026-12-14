param(
    [Parameter(Mandatory)][ValidateSet('Build', 'Attach')][string]$Mode,
    [Parameter(Mandatory)][string]$Image
)
$ErrorActionPreference = 'Stop'
$Image = [IO.Path]::GetFullPath($Image)
if (Test-Path 'W:\') { throw 'Dependency image drive W is already occupied' }

if ($Mode -eq 'Build') {
    $sourceGo = go env GOROOT
    if ($LASTEXITCODE -ne 0) { throw 'Cannot identify the Go toolchain' }
    $newImage = !(Test-Path $Image)
    if ($newImage) {
        $create = Join-Path $env:RUNNER_TEMP 'create-go-disk.txt'
        Set-Content $create "create vdisk file=`"$Image`" maximum=12288 type=expandable" -Encoding ascii
        diskpart /s $create
        if ($LASTEXITCODE -ne 0 -or !(Test-Path $Image)) { throw 'Could not create empty VHDX' }
    }
}

$disk = Mount-DiskImage -ImagePath $Image -Access ReadWrite -NoDriveLetter -PassThru | Get-Disk
if ($disk.IsBoot -or $disk.IsSystem) { throw 'Unexpected system disk' }
if ($Mode -eq 'Build') {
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
    robocopy $sourceGo 'W:\toolchain' /MIR /NFL /NDL /NJH /NJS /NP
    if ($LASTEXITCODE -ge 8) { throw 'Could not copy the Go toolchain' }
} else {
    $partition = @(Get-Partition -DiskNumber $disk.Number | Where-Object Type -eq 'Basic')
    if ($partition.Count -ne 1) { throw 'Expected one data partition' }
    $partition[0] | Set-Partition -NewDriveLetter W
    if ((Get-Volume -DriveLetter W).FileSystemLabel -ne 'FlyctlGo') { throw 'Unexpected image label' }
}

$env:GOROOT = 'W:\toolchain'
$env:Path = "$env:GOROOT\bin;$env:Path"
$env:GOMODCACHE = 'W:\GOMODCACHE'
$env:GOCACHE = 'W:\GOCACHE'
foreach ($path in @($env:GOMODCACHE, $env:GOCACHE)) {
    if ($Mode -eq 'Build' -and !(Test-Path $path)) { New-Item $path -ItemType Directory | Out-Null }
    if (!(Test-Path $path -PathType Container)) { throw "Missing image directory $path" }
}
& "$env:GOROOT\bin\go.exe" version
if ($LASTEXITCODE -ne 0) { throw 'Image toolchain failed' }
if ($Mode -eq 'Build') {
    go list -deps -test -export ./... > $null
    if ($LASTEXITCODE -ne 0) { throw 'Baseline compilation failed' }
    Dismount-DiskImage -ImagePath $Image
} else {
    "GOROOT=$env:GOROOT" >> $env:GITHUB_ENV
    "GOCACHE=$env:GOCACHE" >> $env:GITHUB_ENV
    "GOMODCACHE=$env:GOMODCACHE" >> $env:GITHUB_ENV
    "$env:GOROOT\bin" >> $env:GITHUB_PATH
}
