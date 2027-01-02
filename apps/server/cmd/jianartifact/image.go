package main

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/wcpe/jianartifact/apps/server/internal/contentscan"
	"io"
	"os"
)

func imageCmd(args []string) error {
	if len(args) != 3 || args[0] != "scan" {
		return errors.New("用法：image scan <manifest.json> <按摘要存放的层目录>")
	}
	f, e := os.Open(args[1])
	if e != nil {
		return e
	}
	defer f.Close()
	body, e := io.ReadAll(io.LimitReader(f, (32<<20)+1))
	if e != nil {
		return e
	}
	root, e := os.OpenRoot(args[2])
	if e != nil {
		return e
	}
	defer root.Close()
	result, e := contentscan.ScanImage(context.Background(), body, func(h string) (io.ReadCloser, int64, error) {
		info, err := root.Lstat(h)
		if err != nil || !info.Mode().IsRegular() {
			return nil, 0, contentscan.ErrInvalid
		}
		layer, err := root.Open(h)
		return layer, info.Size(), err
	}, contentscan.RunLayerIsolated)
	if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
		return err
	}
	return e
}
