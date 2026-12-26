package platform

import (
	"fmt"
	"os"
	"path/filepath"
)

func OpenDirectory(path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("需要完整的資料夾路徑")
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("路徑不是資料夾")
	}
	command, err := directoryCommand(path)
	if err != nil {
		return err
	}
	if err := command.Start(); err != nil {
		return err
	}
	go func() { _ = command.Wait() }()
	return nil
}
