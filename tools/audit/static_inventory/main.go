package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"mcmods-cn-backend/tools/audit/internal/routeinventory"
)

type fileFinding struct {
	hash           string
	responsibility string
	finding        string
	note           string
}

var reviewed = map[string]fileFinding{}

var excludedExtensions = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true,
	".ico": true, ".woff": true, ".woff2": true, ".ttf": true, ".zip": true,
	".pdf": true, ".mp3": true, ".mp4": true,
}

func main() {
	frontend := flag.String("frontend", `D:\Project\WebStorm\mcmods-cn-frontend`, "frontend repository")
	output := flag.String("output", "docs/developer/archive/audit/full-project-audit/modules", "output directory")
	reviewLog := flag.String("review-log", "tools/audit/static_inventory/reviewed_files.tsv", "manually maintained review log")
	flag.Parse()

	backend, err := os.Getwd()
	must(err)
	must(loadReviewLog(*reviewLog))
	fmt.Printf("loaded %d manually reviewed file records\n", len(reviewed))
	must(os.MkdirAll(*output, 0o755))
	must(writeFileInventory(filepath.Join(*output, "FILE_COVERAGE_INVENTORY.md"), backend, *frontend))
	must(writeRouteInventory(filepath.Join(*output, "API_ROUTE_INVENTORY.md"), filepath.Join(backend, "internal", "httpapi")))
}

func writeFileInventory(path, backend, frontend string) error {
	type repo struct{ name, root string }
	repos := []repo{{"backend", backend}, {"frontend", frontend}}
	var out strings.Builder
	out.WriteString("# 文件覆盖清单\n\n")
	out.WriteString("本清单由只读工具生成路径和行数。工具不会自动把源码标记为“已完成”；只有本轮实际进行过人工调用链审查的文件才列为已完成，其余第一方源码保持“审查中”。\n\n")
	var firstPartyFiles, completedFiles, excludedFiles, unknownFiles int
	var firstPartyLines, completedLines int
	for _, repo := range repos {
		frozen, err := freeze(repo.root)
		if err != nil {
			return err
		}
		defer frozen.close()
		fmt.Fprintf(&out, "提交 %s，主指纹为 Git blob 内容 SHA-256。旧台账按原始字节或仅换行转换匹配。工作树差异单列。\n\n", frozen.commit)
		out.WriteString("## " + repo.name + "\n\n")
		out.WriteString("| 文件 | 模块 | 行数 | 审查状态 | 主要职责 | 问题 ID | 备注 | 提交 SHA-256 | 工作树 SHA-256 | 差异 |\n| --- | --- | ---: | --- | --- | --- | --- | --- | --- | --- |\n")
		for _, relative := range frozen.paths {
			item, known := reviewed[repo.name+"/"+relative]
			var blob, work facts
			change := "未读取"
			if known || !excludedExtensions[strings.ToLower(filepath.Ext(relative))] {
				blob, err = frozen.read(relative)
				if err != nil {
					return err
				}
				work, err = scanPath(filepath.Join(repo.root, filepath.FromSlash(relative)))
				switch {
				case os.IsNotExist(err):
					change = "已删除"
				case err != nil:
					return err
				case blob.sha == work.sha:
					change = "一致"
				case !blob.binary && !work.binary && blob.lf == work.lf:
					change = "仅换行"
				default:
					change = "内容变化"
				}
			}
			lines := blob.lines
			status, responsibility, finding, firstParty := classify(repo.name, relative, blob)
			if firstParty {
				firstPartyFiles++
				firstPartyLines += lines
				if status == "已完成" {
					completedFiles++
					completedLines += lines
				} else if status == "无法确认" {
					unknownFiles++
				}
			} else if status == "排除" {
				excludedFiles++
			}
			fmt.Fprintf(&out, "| `%s` | %s | %d | %s | %s | %s | %s | %s | %s | %s |\n", escape(relative), escape(module(relative)), lines, status, escape(responsibility), escape(finding), escape(item.note), blob.sha, work.sha, change)
		}
		out.WriteString("\n")
	}
	coverage := float64(0)
	if firstPartyLines > 0 {
		coverage = float64(completedLines) * 100 / float64(firstPartyLines)
	}
	summary := fmt.Sprintf("## 统计\n\n| 指标 | 数量 |\n| --- | ---: |\n| 第一方文件 | %d |\n| 已完成人工审查 | %d |\n| 排除文件 | %d |\n| 无法确认 | %d |\n| 第一方代码/配置行数 | %d |\n| 已完成人工审查行数 | %d |\n| 按行人工覆盖率 | %.2f%% |\n\n", firstPartyFiles, completedFiles, excludedFiles, unknownFiles, firstPartyLines, completedLines, coverage)
	out.WriteString(summary)
	if completedFiles == firstPartyFiles && unknownFiles == 0 {
		out.WriteString("清单中的全部第一方代码/配置文件均已完成逐文件人工语义审查；未开始、审查中和无法确认均为0。排除项按清单理由不计入第一方代码/配置基数。\n")
	} else {
		out.WriteString("未标为已完成的第一方文件仍为“审查中”，因此本清单不能支持“100% 逐行人工审计已经完成”的声明。构建、测试和静态搜索覆盖全部源码，但不等同于人工语义审查。\n")
	}
	return os.WriteFile(path, []byte(out.String()), 0o644)
}

func classify(repo, relative string, blob facts) (status, responsibility, finding string, firstParty bool) {
	ext := strings.ToLower(filepath.Ext(relative))
	key := repo + "/" + filepath.ToSlash(relative)
	if item, ok := reviewed[key]; ok {
		if item.hash == blob.sha || (!blob.binary && (item.hash == blob.lf || item.hash == blob.crlf)) {
			responsibility := item.responsibility
			if responsibility == "" {
				responsibility = responsibilityFor(relative)
			}
			return "已完成", responsibility, item.finding, true
		}
		return "审查中", responsibilityFor(relative), "审查后文件内容已变化，必须重新审查", true
	}
	if excludedExtensions[ext] {
		return "排除", "二进制/媒体资源", "非可执行第一方源码", false
	}
	if ext == ".svg" {
		return "排除", "矢量静态资源", "构建和引用覆盖；未逐路径人工审查", false
	}
	if strings.HasPrefix(relative, "docs/") || ext == ".md" {
		return "排除", "文档", "作为实现证据交叉阅读，不计第一方功能源码", false
	}
	if relative == "package-lock.json" || relative == "go.sum" {
		return "排除", "依赖锁文件", "依赖一致性检查覆盖", false
	}
	if relative == "next-env.d.ts" {
		return "排除", "框架生成声明", "自动生成", false
	}
	return "审查中", responsibilityFor(relative), "尚未逐行人工确认", true
}

func loadReviewLog(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, "\t", 4)
		if len(parts) < 2 {
			return fmt.Errorf("invalid review log line: %q", line)
		}
		responsibility, finding, note := legacyFields(parts)
		reviewed[filepath.ToSlash(strings.TrimSpace(parts[0]))] = fileFinding{
			hash:           strings.ToLower(strings.TrimSpace(parts[1])),
			responsibility: responsibility,
			finding:        finding, note: note,
		}
	}
	return scanner.Err()
}

var problemID = regexp.MustCompile(`\b[A-Z][A-Z0-9]+-[0-9]{2,}\b`)

func legacyFields(parts []string) (role, ids, note string) {
	// v1 has one overloaded field; v2 names the role separately.
	if len(parts) < 3 {
		return "", "", "v1 待确认"
	}
	info := strings.TrimSpace(parts[2])
	if len(parts) == 4 {
		role = info
		info = strings.TrimSpace(parts[3])
	}
	ids = strings.Join(problemID.FindAllString(info, -1), ", ")
	if ids != "" {
		note = strings.Trim(problemID.ReplaceAllString(info, ""), ", ，、;")
	}
	if ids == "" && info != "" && info != "无" {
		if len(parts) == 3 {
			role = info
			note = "v1 职责待确认"
		} else {
			note = info
		}
	}
	return
}

func responsibilityFor(path string) string {
	lower := strings.ToLower(path)
	switch {
	case strings.Contains(lower, "_test.go") || strings.Contains(lower, ".test.") || strings.Contains(lower, ".spec."):
		return "测试"
	case strings.Contains(lower, "database") || strings.Contains(lower, "schema") || strings.Contains(lower, "migration"):
		return "数据库/Schema"
	case strings.Contains(lower, "queue") || strings.Contains(lower, "nats") || strings.Contains(lower, "worker"):
		return "异步任务/队列"
	case strings.Contains(lower, "auth") || strings.Contains(lower, "permission") || strings.Contains(lower, "role"):
		return "认证/权限"
	case strings.Contains(lower, "comment") || strings.Contains(lower, "community"):
		return "社区/评论"
	case strings.Contains(lower, "oss") || strings.Contains(lower, "file") || strings.Contains(lower, "log_share"):
		return "文件/OSS/日志"
	case strings.Contains(lower, "notification") || strings.Contains(lower, "message"):
		return "通知/通信"
	case strings.Contains(lower, "admin"):
		return "后台管理"
	case strings.Contains(lower, "mod") || strings.Contains(lower, "project") || strings.Contains(lower, "catalog"):
		return "项目/资料"
	case strings.HasPrefix(lower, "app/"):
		return "前端页面/组件"
	default:
		return "基础设施/通用"
	}
}

func module(path string) string {
	parts := strings.Split(filepath.ToSlash(path), "/")
	if len(parts) >= 3 && parts[0] == "internal" {
		return strings.Join(parts[:2], "/")
	}
	if len(parts) >= 2 {
		return strings.Join(parts[:2], "/")
	}
	return parts[0]
}

func writeRouteInventory(path, sourceDirectory string) error {
	fset, files, err := routeinventory.ParsePackage(sourceDirectory)
	if err != nil {
		return err
	}
	routes := routeinventory.Routes(fset, files)
	sort.Slice(routes, func(i, j int) bool {
		if routes[i].Path == routes[j].Path {
			return routes[i].Method < routes[j].Method
		}
		return routes[i].Path < routes[j].Path
	})
	var out strings.Builder
	out.WriteString("# API 路由静态清单\n\n")
	out.WriteString("本清单从 `internal/httpapi` 的 Go AST 生成，列出全部注册路由及其外层认证守卫。对象级权限、限流、事务、表和副作用仍需进入 Handler 语义审查，不能仅凭本表断言安全。\n\n")
	out.WriteString("| 方法 | 路径 | 外层守卫 | 权限 | Handler | 注册位置 |\n| --- | --- | --- | --- | --- | --- |\n")
	for _, item := range routes {
		fmt.Fprintf(&out, "| %s | `%s` | %s | `%s` | `%s` | `%s` |\n", item.Method, escape(item.Path), item.Guard, escape(item.Permission), escape(item.Handler), fmt.Sprintf("%s:%d", filepath.Base(item.Position.Filename), item.Position.Line))
	}
	fmt.Fprintf(&out, "\n合计：%d 条路由。\n", len(routes))
	return os.WriteFile(path, []byte(out.String()), 0o644)
}

type facts struct {
	lines         int
	sha, lf, crlf string
	binary        bool
}

func scan(r io.Reader) (facts, error) {
	var result facts
	raw, lf, crlf := sha256.New(), sha256.New(), sha256.New()
	var block [65536]byte
	var normalized, windows []byte
	var pending, tail bool
	for {
		n, err := r.Read(block[:])
		if n > 0 {
			data := block[:n]
			raw.Write(data)
			result.lines += bytes.Count(data, []byte{'\n'})
			result.binary = result.binary || bytes.IndexByte(data, 0) >= 0
			tail = data[n-1] != '\n'
			normalized = normalized[:0]
			if pending {
				normalized = append(normalized, '\r')
			}
			normalized = append(normalized, data...)
			pending = normalized[len(normalized)-1] == '\r'
			if pending {
				normalized = normalized[:len(normalized)-1]
			}
			windows = windows[:0]
			j := 0
			for i, c := range normalized {
				if c == '\r' && i+1 < len(normalized) && normalized[i+1] == '\n' {
					continue
				}
				normalized[j] = c
				j++
				if c == '\n' {
					windows = append(windows, '\r')
				}
				windows = append(windows, c)
			}
			lf.Write(normalized[:j])
			crlf.Write(windows)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return facts{}, err
		}
	}
	if pending {
		lf.Write([]byte{'\r'})
		crlf.Write([]byte{'\r'})
	}
	if tail {
		result.lines++
	}
	result.sha = fmt.Sprintf("%x", raw.Sum(nil))
	result.lf = fmt.Sprintf("%x", lf.Sum(nil))
	result.crlf = fmt.Sprintf("%x", crlf.Sum(nil))
	return result, nil
}
func scanPath(path string) (facts, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return facts{}, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		dest, err := os.Readlink(path)
		if err != nil {
			return facts{}, err
		}
		return scan(strings.NewReader(dest))
	}
	file, err := os.Open(path)
	if err != nil {
		return facts{}, err
	}
	defer file.Close()
	return scan(file)
}
func lineCount(path string) (int, error) { f, err := scanPath(path); return f.lines, err }

type tree struct {
	commit  string
	paths   []string
	objects map[string]string
	cmd     *exec.Cmd
	in      io.WriteCloser
	out     *bufio.Reader
}

func freeze(root string) (*tree, error) {
	run := func(args ...string) ([]byte, error) {
		return exec.Command("git", append([]string{"-C", root}, args...)...).Output()
	}
	sha, err := run("rev-parse", "--verify", "HEAD")
	if err != nil {
		return nil, err
	}
	t := &tree{commit: strings.TrimSpace(string(sha)), objects: map[string]string{}}
	entries, err := run("ls-tree", "-rz", t.commit)
	if err != nil {
		return nil, err
	}
	for _, entry := range strings.Split(string(entries), "\x00") {
		if entry == "" {
			continue
		}
		meta, path, _ := strings.Cut(entry, "\t")
		fields := strings.Fields(meta)
		if len(fields) != 3 || fields[1] != "blob" {
			return nil, fmt.Errorf("unexpected tree entry %q", path)
		}
		t.paths = append(t.paths, path)
		t.objects[path] = fields[2]
	}
	sort.Strings(t.paths)
	t.cmd = exec.Command("git", "-C", root, "cat-file", "--batch")
	t.in, err = t.cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := t.cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	t.out = bufio.NewReader(stdout)
	return t, t.cmd.Start()
}
func (t *tree) close() { t.in.Close(); t.cmd.Wait() }
func (t *tree) read(path string) (facts, error) {
	oid := t.objects[path]
	if _, err := fmt.Fprintln(t.in, oid); err != nil {
		return facts{}, err
	}
	header, err := t.out.ReadString('\n')
	if err != nil {
		return facts{}, err
	}
	fields := strings.Fields(header)
	if len(fields) != 3 || fields[0] != oid || fields[1] != "blob" {
		return facts{}, fmt.Errorf("unexpected blob for %s", path)
	}
	n, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil {
		return facts{}, err
	}
	reader := &io.LimitedReader{R: t.out, N: n}
	result, err := scan(reader)
	if err != nil {
		return facts{}, err
	}
	if end, err := t.out.ReadByte(); err != nil || end != '\n' || reader.N != 0 {
		return facts{}, fmt.Errorf("incomplete blob %s", path)
	}
	return result, nil
}

func escape(value string) string {
	value = strings.ReplaceAll(value, "|", "\\|")
	return strings.ReplaceAll(value, "\n", " ")
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}
