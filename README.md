# Server Express (Core)

![License](https://img.shields.io/badge/License-MIT-dark_green)

这是[Server Express](https://github.com/Zhoucheng133/Server-Express)的一部分，基于Go开发  
This is part of [Server Express](https://github.com/Zhoucheng133/Server-Express). Written in Go

## 并行传输 API

先调用 `SSHLogin(host, port, username, password)`，返回 `OK` 后即可提交任务。每个上传或下载项都有独立的字符串 ID、进度和取消标记。一个批次可混合两个方向，任务运行时可继续提交新批次，同方向也可并行。连接上的目录浏览仍可使用 `SftpList`。

Core 不设批量条目数、活动任务数或上下行并发数的固定上限。每项启动一个 Go 协程，共享当前 SFTP 客户端和 SSH 连接。并发过大可能耗尽内存、文件描述符或服务器资源，任务可能失败。需要控制资源消耗时，调用方可以按自己的窗口大小分批提交。

### C ABI 与所有权

以下五个接口均返回以 NUL 结束的 UTF-8 JSON。调用方持有输入字符串，调用返回后即可释放输入。**每个返回指针都要在读完后调用一次 `FreeString`，包括错误响应**。不要用 Dart 的 `malloc.free` 或系统 `free` 释放 Go 返回的指针。完整声明以构建生成的头文件为准。

```c
char *SftpTransferStart(char *requests);
char *SftpTransferList(void);
char *SftpTransferGet(char *id);
char *SftpTransferCancel(char *id);
char *SftpTransferForget(char *id);
void FreeString(char *ptr);
```

| 接口 | 传入 | 成功响应的 `data` |
| --- | --- | --- |
| `SftpTransferStart` | 非空 JSON 数组 | 按输入顺序排列的 ID 数组。登记完成即返回，不等待传输 |
| `SftpTransferList` | 无 | 按 ID 递增的全部任务快照，空列表为 `[]` |
| `SftpTransferGet` | 单个 ID，例如 C 字符串 `"42"` | 该任务的快照 |
| `SftpTransferCancel` | 单个 ID | 请求取消后的快照。重复取消或取消已结束任务均可 |
| `SftpTransferForget` | 单个 ID | 移除前的快照。只清理终态记录，不删除文件。活动任务会返回错误 |

成功为 `{"ok":true,"data":...}`，调用失败为 `{"ok":false,"error":"unknown task id"}` 等。ID 参数直接传字符串内容，不要再做一次 JSON 编码。ID 在当前库实例存续期间唯一。记录保存在内存中，跨断线保留，直到调用 `Forget` 或进程退出。长时间运行的客户端应定期清理已结束记录。

### 混合提交示例

将以下数组序列化后传给 `SftpTransferStart`。即使只传一个文件也要传数组。

```json
[
  {"direction":"upload","local":"/Users/me/a.txt","remote":"/srv/a.txt"},
  {"direction":"upload","local":"/Users/me/photos","remote":"/srv/photos"},
  {"direction":"download","local":"/Users/me/b.zip","remote":"/srv/b.zip"},
  {"direction":"download","local":"/Users/me/c.pdf","remote":"/srv/c.pdf"}
]
```

示例返回 `{"ok":true,"data":["41","42","43","44"]}`。此时可调用 `SftpTransferCancel("42")`，其余三个任务继续。建议界面每 200–500 ms 调用一次 `SftpTransferList()`，按 ID 更新列表，全部结束后停止轮询。

- `direction` 只接受 `upload` 或 `download`。无论方向如何，`local` 始终指本地，`remote` 始终指服务器。
- 两端都需要完整绝对路径，包含最后一级文件名或目录名。远端使用 POSIX 路径，本地使用当前系统路径，例如 Windows 的 JSON 写法为 `"C:\\Users\\me\\a.txt"`。避免根目录、尾部分隔符、重复分隔符、`.` 和 `..` 路径段。
- 目标父目录必须存在。新接口以独占方式创建目标文件或目录，**不覆盖、不合并**。避免不同任务读写同一路径或相互嵌套的目标。路径不会被锁定，进行中的目标可能可见。
- 一个目录对应一个任务，先递归扫描大小，再依次复制内部文件，保留空目录。需要目录内文件独立并发或独立取消时，预先建立目标父目录，再将每个文件作为独立项提交。源端符号链接和特殊文件不支持。
- JSON、字段、方向或路径格式不合法时整批拒绝。源不存在、权限不足、目标已存在等 I/O 错误只影响对应任务。一个目录中的错误会停止该目录任务，不会回滚已完成的文件。

### 任务快照

```json
{
  "ok": true,
  "data": {
    "id": "42",
    "direction": "upload",
    "local": "/Users/me/photos",
    "remote": "/srv/photos",
    "state": "running",
    "active": true,
    "started_ms": 1790000000000,
    "total_bytes": 5242880,
    "transferred_bytes": 1572864,
    "current_file": "/Users/me/photos/02.jpg",
    "current_file_bytes": 524288,
    "current_file_total_bytes": 4194304
  }
}
```

| 状态 | 含义 |
| --- | --- |
| `scanning` | 正在统计源大小，可能尚无总字节数 |
| `running` | 正在传输，包括创建目录和关闭文件 |
| `cancelling` | 已收到取消请求，正在等待当前 I/O 返回 |
| `completed` | 成功结束 |
| `cancelled` | 已取消 |
| `failed` | 执行失败，快照附带字符串 `error` |

`active` 在前三种状态为真。时间戳使用 Unix 毫秒，终态附带 `finished_ms`。`current_file` 为当前或最后处理的源文件路径。进度为已写入字节数除以扫描得到的总字节数，总量为零时用状态判断。空文件也可以成功。查询返回的 `ok` 表示查询本身是否成功，任务结果请读 `state`。

取消为协作式，不能立即打断已阻塞的网络调用。若写入已经完成，最终状态可能仍是 `completed`。失败或取消时会尝试删除当前未完成的独占目标文件，断网等情况可能留下部分文件。断开连接或成功登录其他服务器时，旧连接的活动任务会收到取消请求，不会迁移或自动重试。

### 旧接口与迁移

旧接口保留给当前客户端，使用原来的 `OK`、`ERR: ...` 或直接 JSON 返回格式。所有返回的 `char *` 同样需要 `FreeString`。

| 接口 | 行为 |
| --- | --- |
| `SSHLogin(host, port, username, password)` / `Disconnect()` | 建立或关闭单个全局连接，端口传字符串 |
| `SftpList(path)` | 返回目录项 JSON 数组，字段为 `name`、`type`、`modified_ms`（修改时间，Unix 毫秒），文件另有 `size` |
| `SftpMkdir(path, name)` / `SftpRename(path, newName)` / `SftpDelete(path)` | 创建目录、同目录重命名、递归删除 |
| `SftpCopy(path, dest, filesJson)` / `SftpMove(path, dest, filesJson)` | 服务器端复制或移动，第三个参数是名称字符串数组的 JSON |
| `SftpUpload(remote, local)` / `SftpDownload(remote, localDir)` | 同步等待完成。旧下载接口会自动追加远程文件名，旧接口可能覆盖已有文件 |
| `SftpTransferProgress()` / `SftpCancel()` | 旧上传、复制、移动共用一个进度和取消通道 |
| `SftpDownloadProgress()` / `SftpCancelDownload()` | 旧下载通道 |

新旧任务互不出现在对方的进度接口中。迁移时先检测 `SftpTransferStart` 符号，将旧下载的本地目录和文件名拼成完整路径，改为一次提交所有选择项，移除上层按方向互斥和串行等待逻辑。每项保存返回的 ID，查询和取消一律按 ID 进行。只有旧动态库才需要回退到旧接口。

## Build | 构建

使用 Go 1.25.4 或兼容版本，启用 cgo 并配置对应平台 C 工具链。从 core 根目录构建整个包，不能只编译 main.go。macOS 可运行 `go test -race ./...`，测试通过内存管道启动 SFTP 服务，无需外部服务器。

构建后将库放入应用对应平台目录并重新构建应用。当前 Android 加载名为 `core.so`。

### macOS

```bash
go build -buildmode=c-shared -ldflags="-s -w" -o build/macos/core.dylib
```

### Windows

```bash
go build -buildmode=c-shared -ldflags="-s -w" -o build/windows/core.dll
```

### iOS

```bash
chmod +x build_ios.sh
./build_ios.sh
```

### Android

#### Windows (Simulator)

```bash
$env:NDK_PATH="C:\path\to\your\android-ndk"

$env:CC="$env:NDK_PATH\toolchains\llvm\prebuilt\windows-x86_64\bin\x86_64-linux-android30-clang.cmd"

$env:CGO_ENABLED="1"
$env:GOOS="android"
$env:GOARCH="amd64"
$env:CGO_ASFLAGS="-target x86_64-linux-android"

go build -buildmode=c-shared -o build/android/core.so
```

#### Windows (arm64)

```bash
$env:NDK_PATH="C:\path\to\your\android-ndk"

$env:CC="$env:NDK_PATH\toolchains\llvm\prebuilt\windows-x86_64\bin\aarch64-linux-android30-clang.cmd"

$env:CGO_ENABLED="1"
$env:GOOS="android"
$env:GOARCH="arm64"

go build -buildmode=c-shared -o build/android/core.so
```

#### macOS (arm64)
```bash
export NDK_PATH=/path/to/your/android-ndk
export CC_PATH=$NDK_PATH/toolchains/llvm/prebuilt/darwin-x86_64/bin/aarch64-linux-android30-clang

CGO_ENABLED=1 \
GOOS=android \
GOARCH=arm64 \
CC=$CC_PATH \
go build -buildmode=c-shared -o build/android/core.so
```
