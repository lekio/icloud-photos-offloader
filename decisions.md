## Engineering decisions

### Recycle Bin implementation

`-softdelete` uses a single PowerShell `Shell.Application` batch invocation,
then polls the original source paths and records `deleted=true` only after the
file is confirmed absent.

This avoids maintaining custom COM or Win32 ABI bindings for a personal tool, at
the cost of depending on `powershell.exe`, handling path escaping and batch
invocation safely, and dealing with asynchronous Shell execution.

### Why not `IFileOperation`

`IFileOperation` is Microsoft's modern Shell API, but Go's standard library and
`golang.org/x/sys/windows` do not provide a typed, maintained wrapper for it.
Using it would require maintaining raw COM vtable calls, GUIDs, HRESULT handling,
Shell-item creation, COM apartment lifetime, and reference counting.

### Why not `SHFileOperationW`

`SHFileOperationW` is easier to call but is the legacy Shell API; Microsoft
recommends `IFileOperation` on Windows Vista and later. It would still require
a custom Go ABI wrapper, UTF-16 double-NUL path buffers, legacy flags, and
careful handling of partial/aborted operations.

### Safety model

The Shell/PowerShell command result is advisory. The filesystem post-check and
the CSV manifest are the authoritative record. A path left present or not
observable within the polling deadline (`<X>`) is recorded as `deleted=false`
and reported as unconfirmed.

Note that observing a file's absence confirms that it has been removed from the
source folder, not strictly that it landed in the Recycle Bin (for example, if
the Recycle Bin is disabled or full on that volume, Shell behavior can vary).