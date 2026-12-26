// Package fileutil 提供從圖片 URL 推導本地檔名的共用邏輯，
// 供 crawler（下載存檔）與 markdown（產生圖片連結）使用，
// 確保下載的檔名與 README 中的連結一致。
package fileutil

import (
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strings"
)

const (
	defaultImageName = "image"
	defaultImageExt  = ".jpg"
)

// invalidNameChars 是檔名中不允許的字元。
// URL path 會先經過 percent-decode，%5C 會還原成反斜線，
// 在 Windows 上是路徑分隔符號，不濾除會造成路徑穿越。
var invalidNameChars = regexp.MustCompile(`[\x00-\x1f\\/:*?"<>|]`)

// ImageFileName 從圖片 URL 推導本地儲存檔名。
// 以 URL path 的最後一段為檔名（忽略 query string 與 fragment）。
// 圖片 URL 來自文章內容（外部可控），因此會濾除非法字元，
// 且副檔名不是圖片格式時（含無副檔名）一律補上 .jpg，
// 避免寫出目標目錄、存成執行檔或覆蓋文章的 README.md。
func ImageFileName(imgURL string) string {
	name := path.Base(imgURL)
	if u, err := url.Parse(imgURL); err == nil {
		name = path.Base(u.Path)
	}
	name = invalidNameChars.ReplaceAllString(name, "")
	if strings.Trim(name, ".") == "" {
		name = defaultImageName
	}
	if !hasImageExt(name) {
		name += defaultImageExt
	}
	return name
}

// hasImageExt 判斷檔名是否為支援的圖片副檔名（不分大小寫）
func hasImageExt(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".jpg", ".jpeg", ".png", ".gif":
		return true
	default:
		return false
	}
}

// ImageFileNames 將圖片 URL 列表轉換為本地檔名列表，與輸入一一對應。
// 不同 URL 推導出相同檔名時，後者在副檔名前加上 _2、_3… 序號後綴，
// 避免同一目錄下互相覆蓋。給定相同輸入時輸出為確定性結果，
// crawler 與 markdown 以同一列表呼叫即可得到一致的檔名。
func ImageFileNames(imgURLs []string) []string {
	names := make([]string, 0, len(imgURLs))
	taken := make(map[string]struct{}, len(imgURLs))
	for _, imgURL := range imgURLs {
		base := ImageFileName(imgURL)
		ext := path.Ext(base)
		stem := strings.TrimSuffix(base, ext)
		name := base
		for i := 2; ; i++ {
			if _, ok := taken[name]; !ok {
				break
			}
			name = fmt.Sprintf("%s_%d%s", stem, i, ext)
		}
		taken[name] = struct{}{}
		names = append(names, name)
	}
	return names
}
