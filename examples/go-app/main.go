package main

import (
	"fmt"
	"os"

	"github.com/wolfeidau/gonk/examples/shared-go/greeting"
)

func main() {
	name := ""
	if len(os.Args) > 1 {
		name = os.Args[1]
	}
	fmt.Println(greeting.Format(name))
}
