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
