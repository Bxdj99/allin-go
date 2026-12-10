package gateway

import (
	"archive/zip"
	"bytes"
	"crypto/ed25519"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// updatePublicKeyHex 是模块更新包的 Ed25519 公钥。
//
// 私钥只在发布机上（仓库外），release.sh 用它给 ZIP 生成同名 .sig。
// root 消费端在应用更新前调用 `allin update-verify <zip> <sig>`，
// 校验失败一律不替换任何活动文件。
//
// 这解决的是「模块 ID / ZIP CRC 不是发布者身份」的问题：
// 交接目录可被非 root 主体写入，只看 id=allin 和 CRC 等于谁都能塞包。
const updatePublicKeyHex = "636456b9dce48eb9922db6f5b86a576c53f3245095f341f4acb784b1424bead2"

// updateRequiredEntries 是新版模块包必须包含的文件。
// 缺任何一项都拒绝安装：半套文件比不更新更危险。
var updateRequiredEntries = []string{
	"module.prop",
	"bin/allin",
	"service.sh",
	"action.sh",
	"uninstall.sh",
	"guard.sh",
	"watchdog.sh",
	"boot-completed.sh",
	"update.sh",
}

// VerifyUpdateArchive 校验签名与包结构，成功时返回 module.prop 里的版本号。
//
// 签名覆盖整个 ZIP 字节；校验通过后仍要检查条目名与关键文件，
// 防止签名包内出现路径穿越或架构不符的二进制。
func VerifyUpdateArchive(zipPath, sigPath string) (string, error) {
	return verifyUpdateArchiveWithKey(zipPath, sigPath, updatePublicKeyHex)
}

// verifyUpdateArchiveWithKey 是带显式公钥的实现，便于测试。
func verifyUpdateArchiveWithKey(zipPath, sigPath, pubHex string) (string, error) {
	data, err := os.ReadFile(zipPath)
	if err != nil {
		return "", fmt.Errorf("读取更新包失败: %w", err)
	}
	sig, err := os.ReadFile(sigPath)
	if err != nil {
		return "", fmt.Errorf("读取签名失败: %w", err)
	}
	pub, err := hex.DecodeString(pubHex)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return "", errors.New("内置公钥损坏")
	}
	if len(sig) != ed25519.SignatureSize {
		return "", fmt.Errorf("签名长度不对（%d 字节，应为 %d）", len(sig), ed25519.SignatureSize)
	}
	if !ed25519.Verify(ed25519.PublicKey(pub), data, sig) {
		return "", errors.New("签名无效：更新包不是由受信任的发布密钥签发的")
	}

	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", fmt.Errorf("ZIP 解析失败: %w", err)
	}
	required := make(map[string]bool, len(updateRequiredEntries))
	for _, name := range updateRequiredEntries {
		required[name] = true
	}
	var version string
	for _, f := range zr.File {
		name := f.Name
		if strings.HasPrefix(name, "/") || strings.Contains(name, "..") {
			return "", fmt.Errorf("更新包含非法路径: %q", name)
		}
		if f.UncompressedSize64 > 64<<20 {
			return "", fmt.Errorf("更新包条目过大: %s", name)
		}
		switch name {
		case "module.prop":
			raw, err := readZipEntry(f, 1<<20)
			if err != nil {
				return "", fmt.Errorf("读取 module.prop 失败: %w", err)
			}
			id, ver := parseModuleProp(raw)
			if id != "allin" {
				return "", fmt.Errorf("模块 id 不是 allin（实际 %q）", id)
			}
			if ver == "" {
				return "", errors.New("module.prop 缺少 version")
			}
			version = ver
		case "bin/allin":
			raw, err := readZipEntry(f, 64)
			if err != nil {
				return "", fmt.Errorf("读取 bin/allin 失败: %w", err)
			}
			if err := checkAArch64ELF(raw); err != nil {
				return "", err
			}
		}
		delete(required, name)
	}
	if len(required) > 0 {
		missing := make([]string, 0, len(required))
		for name := range required {
			missing = append(missing, name)
		}
		return "", fmt.Errorf("更新包缺少必要文件: %s", strings.Join(missing, ", "))
	}
	if version == "" {
		return "", errors.New("更新包没有可用的版本号")
	}
	return version, nil
}

func readZipEntry(f *zip.File, limit int64) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(io.LimitReader(rc, limit))
}

func parseModuleProp(raw []byte) (id, version string) {
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "id=") {
			id = strings.TrimSpace(strings.TrimPrefix(line, "id="))
		}
		if strings.HasPrefix(line, "version=") {
			version = strings.TrimSpace(strings.TrimPrefix(line, "version="))
		}
	}
	return id, version
}

// checkAArch64ELF 确认二进制是 AArch64 的 ELF64。
// 包是从 GitHub 下载的，架构不符会在设备上直接 Exec format error。
func checkAArch64ELF(hdr []byte) error {
	if len(hdr) < 20 || hdr[0] != 0x7f || hdr[1] != 'E' || hdr[2] != 'L' || hdr[3] != 'F' {
		return errors.New("bin/allin 不是 ELF 文件")
	}
	if hdr[4] != 2 { // ELFCLASS64
		return errors.New("bin/allin 不是 64 位 ELF")
	}
	if binary.LittleEndian.Uint16(hdr[18:20]) != 0xB7 { // EM_AARCH64
		return errors.New("bin/allin 不是 AArch64 架构")
	}
	return nil
}
