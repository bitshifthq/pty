# pty

Cross-platform PTY for Go.

Start interactive processes, read and write terminal streams, resize the terminal, and wait for the child to exit. The package uses native Unix pseudoterminals and Windows ConPTY.

## Quick start

### Install

Requires Go 1.27 or later.

```sh
go get github.com/bitshifthq/pty
```

### Example

`go run ./examples/interactive` starts a Unix shell in a PTY, prints `ready`, and sends input so the shell can exit.

```go
package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/bitshifthq/pty"
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	session, err := pty.Start(
		ctx,
		"/bin/sh",
		[]string{"-c", "printf 'ready\\n'; read reply"},
		pty.Options{
			Size: pty.Size{Cols: 100, Rows: 30},
		},
	)
	if err != nil {
		panic(err)
	}
	defer session.Close()

	output := bufio.NewReader(session)
	line, err := output.ReadString('\n')
	if err != nil {
		panic(err)
	}
	fmt.Println(strings.TrimSpace(line))

	sent := make(chan error, 1)
	go func() {
		_, err := io.WriteString(session, "continue\n")
		sent <- err
	}()

	if _, err := io.Copy(io.Discard, output); err != nil {
		panic(err)
	}
	if err := <-sent; err != nil {
		panic(err)
	}

	if _, err := session.Wait(); err != nil {
		panic(err)
	}
}
```

## Platform support

| Platform | Compatibility |
| --- | --- |
| Linux | amd64, arm64, ppc64le, s390x, and loong64. Requires devpts and `/dev/ptmx`. |
| macOS | macOS 15 or later on Intel and Apple Silicon. |
| Windows | Windows Server 2019, 2022, and 2025 on x64. Windows 11 on ARM64. ConPTY uses character cells for resizing. |
| FreeBSD | FreeBSD 15.1 on amd64 and arm64. |
| OpenBSD | OpenBSD 8.0 on amd64 and arm64. |
| NetBSD | NetBSD 11.1 on amd64 and arm64. |
| DragonFly BSD | DragonFly BSD 6.4.2 on amd64. |
| Solaris | Solaris 11.4 CBE on amd64. |
| illumos | OmniOS r151060 on amd64. |

## License

[Apache License 2.0](LICENSE).
