param(
  [string]$ExecutablePath = (Join-Path $PSScriptRoot '..\firebase-admin-mcp.exe')
)

$ErrorActionPreference = 'Stop'

$Executable = Resolve-Path `
  -LiteralPath $ExecutablePath

$Requests = @(
  '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}',
  '{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}'
)

$Output = $Requests |
  & $Executable.Path

if ($LASTEXITCODE -ne 0) {
  throw "MCP server exited with code $LASTEXITCODE"
}

$Responses = $Output |
  ForEach-Object {
    ConvertFrom-Json `
      -InputObject $_
  }

$Initialize = $Responses |
  Where-Object {
    $_.id -eq 1
  }

if ($Initialize.result.serverInfo.name -ne 'firebase-admin-mcp') {
  throw "Unexpected server name: $($Initialize.result.serverInfo.name)"
}

$ToolList = $Responses |
  Where-Object {
    $_.id -eq 2
  }

if ($ToolList.result.tools.Count -lt 1) {
  throw 'The MCP server returned no tools'
}

Write-Output "Protocol smoke test passed: $($ToolList.result.tools.Count) tools advertised"
