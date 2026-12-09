package main

import (
	"fmt"
	"os"

	"gofs/internal/block"
	"gofs/internal/inode"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: gofs demo")
		os.Exit(2)
	}
	dev := block.NewMem(4, 64)
	data := make([]byte, 64)
	copy(data, "hello")
	_ = dev.Write(0, data)
	got, err := dev.Read(0)
	fmt.Println("read", string(got[:5]), err)

	tab := inode.NewTable(8)
	id, _ := tab.Alloc()
	fmt.Println("inode", id, "used", tab.Used())
}
