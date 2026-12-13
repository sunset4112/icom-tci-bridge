//go:build !windows

package main

import "fmt"

func main() {
	fmt.Println("icom-tci-gui is for Windows (GOOS=windows). On macOS, use ICOM-TCI-Bridge.app or cmd/icom-tci-bridge.")
}
