package common

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

func CreateDirectoryIfNotExists(dirPath string, perm fs.FileMode) error {
	if _, err := os.Stat(dirPath); os.IsNotExist(err) {
		// If the directory doesn't exist, create it
		return os.MkdirAll(dirPath, perm)
	}

	return nil
}

func RemoveDirOrFilePathIfExists(dirOrFilePath string) (err error) {
	if _, err = os.Stat(dirOrFilePath); err == nil {
		os.RemoveAll(dirOrFilePath)
	}

	return err
}

func LoadJSON[TReturn any](path string) (*TReturn, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("failed to open %v. error: %w", path, err)
	}

	defer f.Close()

	var value TReturn

	if err = json.NewDecoder(f).Decode(&value); err != nil {
		return nil, fmt.Errorf("failed to decode %v. error: %w", path, err)
	}

	return &value, nil
}

// Loads config from defined path or from root
// Prefix defined as: (prefix)_config.json
func LoadConfig[TReturn any](configPath string, configPrefix string) (*TReturn, error) {
	var (
		config *TReturn
		err    error
	)

	if configPath == "" {
		ex, err := os.Executable()
		if err != nil {
			return nil, err
		}

		if prfx := strings.TrimSpace(configPrefix); prfx != "" {
			configPath = filepath.Join(filepath.Dir(ex), strings.Join([]string{prfx, "config.json"}, "_"))
		} else {
			configPath = filepath.Join(filepath.Dir(ex), "config.json")
		}
	}

	config, err = LoadJSON[TReturn](configPath)
	if err != nil {
		return nil, err
	}

	return config, nil
}

func SaveJSON[TObj any](path string, obj TObj, pretty bool) error {
	f, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("failed to create %v. error: %w", path, err)
	}

	defer f.Close()

	encoder := json.NewEncoder(f)
	if pretty {
		encoder.SetIndent("", "    ")
	}

	if err = encoder.Encode(&obj); err != nil {
		return fmt.Errorf("failed to encode %v. error: %w", path, err)
	}

	return nil
}

// SaveJSONAtomic writes the JSON to a temporary file next to path and renames it over path, so a
// reader never sees a half written file and a failed write keeps the old content. The file gets
// exactly the given mode (the temp file is created 0600 and never wider than mode while it holds
// data). Use it for files that carry credentials. A symlink at path is resolved first, so the
// file it points to is replaced and the link stays. The parent directory is not fsynced: after a
// crash the rename may be lost, never half applied.
func SaveJSONAtomic[TObj any](path string, obj TObj, pretty bool, mode os.FileMode) (err error) {
	if resolved, resolveErr := filepath.EvalSymlinks(path); resolveErr == nil {
		path = resolved
	}

	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("failed to create temporary file for %v. error: %w", path, err)
	}

	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()

	encoder := json.NewEncoder(tmp)
	if pretty {
		encoder.SetIndent("", "    ")
	}

	if err = encoder.Encode(&obj); err != nil {
		return fmt.Errorf("failed to encode %v. error: %w", path, err)
	}

	if err = tmp.Chmod(mode); err != nil {
		return fmt.Errorf("failed to set the mode of %v. error: %w", path, err)
	}

	if err = tmp.Sync(); err != nil {
		return fmt.Errorf("failed to sync %v. error: %w", path, err)
	}

	if err = tmp.Close(); err != nil {
		return fmt.Errorf("failed to close %v. error: %w", path, err)
	}

	if err = os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("failed to replace %v. error: %w", path, err)
	}

	return nil
}

// LoadChainIDsConfig loads the chain ids config like LoadConfig and validates it (a bitcoin chain
// must name a supported network). Every place that reads the chain ids file must use it.
func LoadChainIDsConfig(configPath string, configPrefix string) (*ChainIDsConfigFile, error) {
	config, err := LoadConfig[ChainIDsConfigFile](configPath, configPrefix)
	if err != nil {
		return nil, err
	}

	if err := config.Validate(); err != nil {
		return nil, fmt.Errorf("invalid chain ids config: %w", err)
	}

	return config, nil
}
