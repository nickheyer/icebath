package approvals

import (
	"regexp"
	"strings"
)

// Patterns matching code or script text that may modify files across supported interpreters (python, node, deno, bun, ruby, perl, php),
// PowerShell, cmd, and inline shell snippets. Child process launches also match because their side effects cannot be seen statically.
var codeWrites = regexp.MustCompile(`(?i)` + strings.Join([]string{
	// File-open calls using write modes: open(p, "w"), tarfile.open(p, "w:gz"), File.new(p, "a+"), fopen($p, 'c'), ZipFile(p, "w"),
	// parenthesized or bare calls, keyword mode arguments, perl write/pipe open forms, and low-level write flags. Quoted strings that are
	// not valid mode flags (such as paths starting with a mode letter) are excluded.
	`open\s*\([^)]*['"][rbt]*[wxac+][rbtwxac+es]*(?::[\w|:-]*)?['"]`,
	`\bnew\s*\([^)]*,\s*['"][rbt]*[wxac+][a-z+]{0,2}['"]`,
	`\b\w*File(?:IO)?\s*\([^)]*,\s*['"][rbt]*[wxa+][rbtwxa+]*['"]`,
	`\b(?:open|new)\b[^\n;(]*,\s*['"][rbt]*[wxac+][a-z+]{0,2}['"]`,
	`\bopen\b[^\n;]*['"]\s*(?:\+?>{1,2}|\+<|\|)`,
	`\b(?:mode|flags?)\s*(?::|=>?)\s*['"][rbt]*[wxac+]`,
	`\bO_(?:WRONLY|RDWR|CREAT|TRUNC|APPEND)\b`,
	// Calls that write text or bytes to a file
	`\.write(?:_text|_bytes|lines|str|all|ln)?\s*\(`,
	`(?:write|append)File(?:Sync)?`,
	`\b(?:fwrite|fputs|fputcsv|file_put_contents|binwrite|syswrite|sysopen|pwrite|writev|write_text|write_bytes|writelines|` +
		`writeTextFile(?:Sync)?|createWriteStream|output(?:File|Json)(?:Sync)?|writeJson(?:Sync)?)\b`,
	`\b(?:File|IO|Pathname)\s*(?:\.|::)\s*(?:bin)?write\b`,
	// Calls that remove, rename, link, create or copy files, or change their modes, owners and times
	`\b(?:unlink|link|hardlink_to|link_to|rmtree|removedirs|remove|rmdir|rename|truncate|chmod|chown|mkdir|makedirs|symlink|copyfile|` +
		`copytree|copy2?|move|touch)\s*\(`,
	`\b(?:delete|destroy|erase|rm|rm_r|rm_f|rm_rf|cp|cp_r|mv|ln|ln_s|ln_sf|install|remove_entry|remove_entry_secure|remove_dir|` +
		`remove_file|remove_tree|removeSync|emptyDir(?:Sync)?|ensure(?:File|Dir|Link|Symlink)(?:Sync)?|mkdir_p|mkdirs|mkdirp|mkpath|` +
		`make_path|mkdtemp|mkstemp|mkfifo|mknod|lchmod|lchown|fchmod|fchown|ftruncate|utime|utimes|lutimes|futimes|symlink_to|rename_to|` +
		`copy_file|copy_entry|copy_stream|copyfileobj|copymode|copystat|move_uploaded_file|unpack_archive|make_archive|extractall|` +
		`sendfile|dump|save|savefig|savetxt|savez|to_csv|to_json|to_pickle|to_parquet|to_excel|to_feather|tofile)\s*\(`,
	// Ruby file-class write methods, written with or without parentheses
	`\b(?:File|FileUtils|Dir|Pathname)\s*(?:\.|::)\s*(?:delete|unlink|rename|truncate|chmod|lchmod|chown|lchown|utime|symlink|link|mkfifo|` +
		`rm\w*|remove\w*|mv|move|cp\w*|copy\w*|ln\w*|install|touch|mkdir\w*|makedirs|mkpath|rmdir|rmtree|chmod_R|chown_R)\b`,
	`\.(?:delete|unlink|rmtree|rmdir|rm_rf|rm_r|rm_f|truncate)\b`,
	`\bos\.replace\s*\(`,
	`\.replace\s*\(\s*(?:Path|['"]/)`,
	`(?:rm|unlink|link|rename|mkdir|copyFile|cp)Sync`,
	`\bhardlink\b`,
	`\bmklink\b`,
	`createhardlink`,
	// PowerShell cmdlets, short aliases at statement starts, and .NET file APIs
	`\b(?:set|add|clear)-content\b`,
	`\bout-file\b`,
	`\b(?:remove|new|copy|move|rename)-item\b`,
	`\b(?:export-\w+|tee-object|start-transcript|expand-archive|compress-archive|set-acl)\b`,
	`(?:^|[\s(])-outfile\b`,
	`(?:^|[;|&{(\n])\s*(?:ri|mi|ni|cpi|rni|clc|sc|ac|si|md)\s`,
	`\[(?:system\.)?io\.(?:file|directory|fileinfo|directoryinfo|streamwriter|filestream)\]`,
	`\b(?:system\.)?io\.(?:streamwriter|filestream)\b`,
	`\.(?:delete|moveto|copyto|create|createtext|appendtext|openwrite|setattributes|writealltext|writeallbytes|writealllines|` +
		`appendalltext|appendalllines)\s*\(`,
	// File redirections, in-place editors, and file-writing commands in shell text or at the head of an argument list
	`(?:^|[\s;|&])>{1,2}`,
	`\bsed\s+-i`,
	`\b(?:mv|rm|cp|tee|touch|ln|link|unlink|rename|rmdir|mkdir|chmod|chown|chgrp|truncate|shred|dd|install|rsync|del|erase|rd|ren|move|` +
		`copy|xcopy|robocopy|delete)\s`,
	`['"](?:mv|rm|cp|tee|touch|ln|link|unlink|rename|rmdir|mkdir|chmod|chown|chgrp|truncate|shred|dd|install|rsync|del|erase|rd|ren|move|` +
		`copy|xcopy|robocopy|sed|sh|bash|zsh|dash|ksh|fish|cmd|powershell|pwsh)(?:\.exe)?['"]`,
	// Subprocess invocations or shell command execution
	`\b(?:subprocess|child_process|os\.(?:system|popen|execute|startfile|exec[lv]p?e?|spawn[lv]p?e?|posix_spawnp?)|pty\.spawn|shell_exec|` +
		`passthru|proc_open|pcntl_exec|popen|Open3|execSync|execFileSync|execFile|spawnSync|Deno\.(?:run|Command)|Bun\.spawn(?:Sync)?|` +
		`Process\.(?:spawn|exec)|Kernel\.(?:system|exec|spawn)|start-process|invoke-expression|iex|invoke-command)\b`,
	`\b(?:system|exec|spawn)\s*[({'"\[$@]`,
	`\b(?:system|exec|spawn)\s+\w`,
	`\bqx\s*[^\w\s]`,
	`%x\s*[\[({<|!/]`,
}, "|"))

// writesFiles reports whether script or inline code text may modify files.
func writesFiles(code string) bool {
	return codeWrites.MatchString(code)
}
