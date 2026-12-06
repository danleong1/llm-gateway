// Command gwctl holds small admin helpers.
//
//	gwctl genkey        print a new API key and the hash to put in config
//	gwctl hash <key>    print the hash of an existing key
package main

import (
	"fmt"
	"os"

	"github.com/danleong1/llm-gateway/internal/auth"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	switch os.Args[1] {
	case "genkey":
		key, hash, err := auth.GenerateKey()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Printf("key:  %s   (give this to the client; it is not stored)\nhash: %s   (put this in config)\n", key, hash)
	case "hash":
		if len(os.Args) != 3 {
			usage()
		}
		fmt.Println(auth.HashKey(os.Args[2]))
	default:
		usage()
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: gwctl genkey | gwctl hash <key>")
	os.Exit(2)
}
