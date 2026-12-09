param(
    [Parameter(Mandatory)][ValidateSet('Build', 'Attach')][string]$Mode,
    [Parameter(Mandatory)][string]$Image
)
$ErrorActionPreference = 'Stop'
$Image = [IO.Path]::GetFullPath($Image)
if (Test-Path 'W:\') { throw 'Benchmark drive W is already occupied' }

if ($Mode -eq 'Build') {
    if (Test-Path $Image) { throw "Image already exists: $Image" }
    $sourceGo = go env GOROOT
    if ($LASTEXITCODE -ne 0) { throw 'Cannot identify the Go toolchain' }
    $create = Join-Path $env:RUNNER_TEMP 'create-go-disk.txt'
    Set-Content $create "create vdisk file=`"$Image`" maximum=12288 type=expandable" -Encoding ascii
    diskpart /s $create
    if ($LASTEXITCODE -ne 0 -or !(Test-Path $Image)) { throw 'Could not create empty VHDX' }
}

$disk = Mount-DiskImage -ImagePath $Image -Access ReadWrite -NoDriveLetter -PassThru | Get-Disk
if ($disk.IsBoot -or $disk.IsSystem) { throw 'Unexpected system disk' }
if ($Mode -eq 'Build') {
    if ($disk.PartitionStyle -ne 'RAW') { throw 'Expected an empty image' }
    $disk | Initialize-Disk -PartitionStyle GPT
    $partition = New-Partition -DiskNumber $disk.Number -UseMaximumSize -DriveLetter W
    $partition | Format-Volume -FileSystem NTFS -NewFileSystemLabel 'FlyctlGo' -Confirm:$false | Out-Null
    robocopy $sourceGo 'W:\toolchain' /E /NFL /NDL /NJH /NJS /NP
    if ($LASTEXITCODE -ge 8) { throw 'Could not copy the Go toolchain' }
} else {
    $partition = @(Get-Partition -DiskNumber $disk.Number | Where-Object Type -eq 'Basic')
    if ($partition.Count -ne 1) { throw 'Expected one data partition' }
    $partition[0] | Set-Partition -NewDriveLetter W
    if ((Get-Volume -DriveLetter W).FileSystemLabel -ne 'FlyctlGo') { throw 'Unexpected image label' }
}

$env:GOROOT = 'W:\toolchain'
$env:Path = "$env:GOROOT\bin;$env:Path"
"GOROOT=$env:GOROOT" >> $env:GITHUB_ENV
"$env:GOROOT\bin" >> $env:GITHUB_PATH
foreach ($item in @('GOMODCACHE', 'GOCACHE')) {
    $path = go env $item
    if ($LASTEXITCODE -ne 0) { throw "Cannot locate $item" }
    $target = "W:\$item"
    if ($Mode -eq 'Build') { New-Item $target -ItemType Directory | Out-Null }
    if (!(Test-Path $target -PathType Container)) { throw "Missing image directory $target" }
    if (Test-Path $path) { Move-Item $path "$path.before-flyctl-benchmark" }
    New-Item -ItemType Directory -Force -Path (Split-Path $path) | Out-Null
    New-Item -ItemType Junction -Path $path -Target $target | Out-Null
}
go version
if ($LASTEXITCODE -ne 0) { throw 'Image toolchain failed' }
if ($Mode -eq 'Build') {
    go list -deps -test -export ./... > $null
    if ($LASTEXITCODE -ne 0) { throw 'Baseline compilation failed' }
    Dismount-DiskImage -ImagePath $Image
}
