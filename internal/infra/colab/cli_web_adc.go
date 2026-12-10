package colab

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const cliWebADCFile = "web-adc.json"

var errCLIWebCommand = errors.New("网页授权的 Colab CLI 环境请通过公开运行时 API 管理实例")

func privateCLIPath(info os.FileInfo) bool {
	return runtime.GOOS == "windows" || info.Mode().Perm()&0077 == 0
}

// WriteCLIWebADC installs one authorized_user grant from the console's own
// Google OAuth client in a newly allocated, private account directory.
func WriteCLIWebADC(dir, clientID, clientSecret, refreshToken string) error {
	if !filepath.IsAbs(dir) || strings.TrimSpace(clientID) == "" || strings.TrimSpace(clientSecret) == "" || strings.TrimSpace(refreshToken) == "" {
		return errors.New("缺少有效的 CLI 环境或 Google 网页授权信息")
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || !privateCLIPath(info) {
		return errors.New("CLI 环境目录或权限不正确")
	}
	tmp, err := os.CreateTemp(dir, ".web-adc-*")
	if err != nil {
		return errors.New("无法创建 CLI 网页凭据")
	}
	defer os.Remove(tmp.Name())
	grant := struct {
		Type         string   `json:"type"`
		ClientID     string   `json:"client_id"`
		ClientSecret string   `json:"client_secret"`
		RefreshToken string   `json:"refresh_token"`
		Scopes       []string `json:"scopes"`
	}{"authorized_user", clientID, clientSecret, refreshToken, strings.Fields(DefaultGoogleScopes)}
	err = json.NewEncoder(tmp).Encode(grant)
	if err == nil {
		err = tmp.Sync()
	}
	closeErr := tmp.Close()
	if err != nil || closeErr != nil {
		return errors.New("无法保存 CLI 网页凭据")
	}
	// Publish the complete 0600 file without replacing a prior account grant.
	if err := os.Link(tmp.Name(), filepath.Join(dir, cliWebADCFile)); err != nil {
		return errors.New("无法安装 CLI 网页凭据，环境可能已登记")
	}
	return nil
}

// A missing file is normal for profiles authenticated interactively using
// the upstream CLI keyring. An unreadable or unsafe ADC file must fail closed.
func cliWebADCPath(dir string, home os.FileInfo) (string, error) {
	path := filepath.Join(dir, cliWebADCFile)
	file, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil || !file.Mode().IsRegular() || !privateCLIPath(home) || !privateCLIPath(file) {
		return "", errors.New("CLI 网页凭据文件或权限不正确")
	}
	return path, nil
}
