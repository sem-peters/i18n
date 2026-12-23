package main

import "os"

var version = "dev"

func main() {
	os.Exit(execute(version, os.Args[1:]))
}
