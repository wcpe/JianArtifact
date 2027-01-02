package main

import (
	"encoding/json"
	"errors"
	"github.com/wcpe/jianartifact/apps/server/internal/advisory"
	"os"
	"time"
)

func advisoryCmd(args []string) error {
	dir := os.Getenv("JIAN_DATA_DIR")
	var output any
	var err error
	switch {
	case len(args) == 2 && args[0] == "import":
		output, err = advisory.Import(dir, args[1])
	case len(args) == 1 && args[0] == "status":
		output, err = advisory.State(dir)
	case len(args) == 4 && args[0] == "query":
		output, err = advisory.Query(dir, args[1], args[2], args[3], 7*24*time.Hour)
	default:
		return errors.New("用法：vuln import <快照> | status | query <生态> <包名> <版本>")
	}
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(output)
}
