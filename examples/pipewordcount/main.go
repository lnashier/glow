package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/lnashier/glow/pipe"
)

func main() {
	if err := run(); err != nil {
		fmt.Println("err:", err)
		os.Exit(1)
	}
}

func run() error {
	p := pipe.New()

	// Lines are shared between four replicas
	words := pipe.Read(p, readLines, pipe.Key("lines")).
		Map(splitWords, pipe.Key("words"), pipe.Replicas(4))

	// Both steps receive all the words
	total := words.Count(pipe.Key("total"))
	tests := words.
		Filter(func(word string) bool { return strings.HasPrefix(word, "test") }, pipe.Key("tests")).
		Count(pipe.Key("total-tests"))

	if err := p.Draw("bin/network.gv"); err != nil {
		return err
	}
	if err := p.Run(context.Background()); err != nil {
		return err
	}
	fmt.Println("Words:", total.Value())
	fmt.Println("Words starting with test:", tests.Value())
	return p.Draw("bin/network-tally.gv")
}

func readLines(_ context.Context, emit pipe.Emit[string]) error {
	f, err := os.Open("test.txt")
	if err != nil {
		return err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		if !emit(scanner.Text()) {
			return nil
		}
	}
	return scanner.Err()
}

func splitWords(_ context.Context, line string, emit pipe.Emit[string]) error {
	for word := range strings.FieldsSeq(line) {
		if !emit(word) {
			return nil
		}
	}
	return nil
}
