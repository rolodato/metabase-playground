# Installs the latest mbp release on Windows, or updates it (run `mbp down` first):
#
#	irm https://raw.githubusercontent.com/rolodato/metabase-playground/main/install.ps1 | iex
#
# The files go to %LOCALAPPDATA%\Programs\mbp, which is added to the user's PATH; no administrator needed.
# MBP_INSTALL_URL is another place to download from (CI). Works in Windows PowerShell 5.1 too.
& { # a scope of its own: `iex` runs this in the user's shell. For the same reason: throw, not exit
	$ErrorActionPreference = 'Stop'
	$ProgressPreference = 'SilentlyContinue' # the progress bar of 5.1 makes a download many times slower
	[Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12

	$url = if ($env:MBP_INSTALL_URL) { $env:MBP_INSTALL_URL } else { 'https://github.com/rolodato/metabase-playground/releases/latest/download' }
	$dir = Join-Path $env:LOCALAPPDATA 'Programs\mbp'
	$exe = Join-Path $dir 'mbp.exe'
	$name = 'mbp-windows-amd64' # also on arm64, which emulates it

	# Windows locks the exe of a running program
	if (Get-Process mbp -ErrorAction SilentlyContinue | Where-Object Path -eq $exe) {
		throw 'mbp is running; run "mbp down", then install again'
	}

	$tmp = Join-Path ([IO.Path]::GetTempPath()) "mbp-install-$([guid]::NewGuid())"
	New-Item -ItemType Directory $tmp | Out-Null
	try {
		foreach ($f in "$name.tar.gz", 'SHA256SUMS') {
			Write-Host "Downloading $url/$f -> $(Join-Path $tmp $f)"
			Invoke-WebRequest "$url/$f" -OutFile (Join-Path $tmp $f) -UseBasicParsing
		}
		$line = Get-Content (Join-Path $tmp 'SHA256SUMS') | Where-Object { $_.EndsWith("$name.tar.gz") }
		# not Get-FileHash: a 5.1 started from PowerShell 7 does not find it
		$hash = [BitConverter]::ToString([Security.Cryptography.SHA256]::Create().ComputeHash([IO.File]::ReadAllBytes((Join-Path $tmp "$name.tar.gz")))) -replace '-'
		if (-not $line -or ($line -split '\s+')[0] -ne $hash) { throw "the checksum of $name.tar.gz is not the one in SHA256SUMS" }

		& "$env:SystemRoot\System32\tar.exe" -xzf (Join-Path $tmp "$name.tar.gz") -C $tmp
		if ($LASTEXITCODE) { throw "could not unpack $name.tar.gz" }
		New-Item -ItemType Directory -Force $dir | Out-Null
		Copy-Item (Join-Path $tmp "$name\*") $dir -Recurse -Force
	} finally {
		Remove-Item -Recurse -Force $tmp
	}
	Write-Host "Installed $exe"

	# through the registry: [Environment] would write the %VARIABLES% of the other entries expanded
	$key = [Microsoft.Win32.Registry]::CurrentUser.CreateSubKey('Environment')
	$path = [string]$key.GetValue('Path', '', 'DoNotExpandEnvironmentNames')
	if (($path -split ';') -notcontains $dir) {
		$key.SetValue('Path', (@($path.TrimEnd(';'), $dir) -ne '' -join ';'), 'ExpandString')
		[Environment]::SetEnvironmentVariable('MBP_INSTALL_DUMMY', $null, 'User') # tells running programs to read it again
		Write-Host "Added $dir to your PATH (new terminals have it, and this one)"
	}
	$key.Close()
	if (($env:Path -split ';') -notcontains $dir) { $env:Path = "$env:Path;$dir" }

	$found = (Get-Command mbp -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1).Source
	if ($found -ne $exe) { Write-Warning "$found comes first on your PATH" }
	if (-not (Get-Command git -ErrorAction SilentlyContinue)) { Write-Warning 'mbp needs git: winget install Git.Git' }
}
