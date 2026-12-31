#!/usr/bin/env node
// pi-agent —— AICR 审查平台与 Pi Coding Agent 之间的 headless 适配层。
//
// 平台（internal/analyzer/piagent.go）以子进程方式调用：
//   pi-agent run --input <input.json> --output <report.json> --workdir <dir>
// Pi 本身没有这个子命令，这里用 Pi SDK 在进程内完成一次非交互审查，
// 并把结果写成平台约定的 report.json（见 internal/analyzer/pipeline.go 的
// PiAgentInput / PiAgentReport）。Go 侧代码无需任何改动。
//
// 安全：agent 只被授予 read/grep/find/ls/bash（用于 git diff 等只读命令），
// 不授予 write/edit；不加载被审仓库内的 AGENTS.md，避免仓库内容反向操纵审查。

import { spawnSync } from "node:child_process";
import { mkdirSync, writeFileSync, readFileSync, existsSync, rmSync, readdirSync, unlinkSync, lstatSync, symlinkSync } from "node:fs";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { setGlobalDispatcher, Agent } from "undici";
import {
  createAgentSession,
  DefaultResourceLoader,
  ModelRuntime,
  SessionManager,
  SettingsManager,
} from "@earendil-works/pi-coding-agent";
import { Type } from "typebox";

// 给所有出站 HTTP（LLM API）设硬超时，防止单个请求挂起导致整个审查僵死
// （观察到某些大请求会一直 ESTABLISHED 但无数据，进程卡在 ep_poll）。
setGlobalDispatcher(new Agent({
  connect: { timeout: 15_000 },
  headersTimeout: 300_000,
  bodyTimeout: 300_000,
}));

const __dirname = dirname(fileURLToPath(import.meta.url));

// ---------- 参数解析 ----------
function parseArgs(argv) {
  const args = argv.slice(2);
  if (args[0] !== "run") {
    throw new Error(`不支持的子命令：${args[0] ?? "(空)"}，仅支持 "run"`);
  }
  const opts = {};
  for (let i = 1; i < args.length; i++) {
    if (args[i] === "--input") opts.input = args[++i];
    else if (args[i] === "--output") opts.output = args[++i];
    else if (args[i] === "--workdir") opts.workdir = args[++i];
  }
  if (!opts.input || !opts.output || !opts.workdir) {
    throw new Error("用法：pi-agent run --input <path> --output <path> --workdir <dir>");
  }
  return opts;
}

// ---------- git 封装 ----------
function git(cwd, args, extraEnv = {}) {
  const r = spawnSync("git", args, {
    cwd,
    encoding: "utf8",
    env: { ...process.env, GIT_TERMINAL_PROMPT: "0", ...extraEnv },
    maxBuffer: 256 * 1024 * 1024,
  });
  if (r.status !== 0) {
    throw new Error(`git ${args.join(" ")} 失败：${(r.stderr || r.stdout || "").trim()}`);
  }
  return (r.stdout || "").trim();
}

// 把可能含内联凭据的 https URL 归一化为带 access_token 的形式。
function authenticatedCloneURL(cloneURL, token) {
  if (!token || !/^https?:\/\//i.test(cloneURL)) return cloneURL;
  const url = new URL(cloneURL);
  url.username = encodeURIComponent(token);
  url.password = "";
  return url.toString();
}

// 清理上次审查被强杀（25 分钟超时 / 容器重启）时 git 残留的 *.lock 文件。
// Go 侧已按 repoID 串行（repoLocks），进入这里时该仓库不可能有其它活着的 git 进程，
// 因此 .git 下所有锁文件都是孤儿，可安全删除，否则 checkout/fetch 会报 index.lock exists。
function pruneStaleLocks(gitDir) {
  const removed = [];
  const walk = (dir) => {
    let entries;
    try { entries = readdirSync(dir, { withFileTypes: true }); } catch { return; }
    for (const e of entries) {
      const p = join(dir, e.name);
      if (e.isDirectory()) {
        walk(p);
      } else if (e.isFile() && e.name.endsWith(".lock")) {
        try {
          unlinkSync(p);
          removed.push(p);
        } catch { /* 忽略删除失败 */ }
      }
    }
  };
  walk(gitDir);
  if (removed.length > 0) {
    process.stderr.write(`[stage] 清理了 ${removed.length} 个残留 git 锁文件（上次进程可能被中断）\n`);
  }
}

// 准备被审仓库到 <workdir>/src：没有则 clone，有则 fetch 并 checkout 到目标 commit。
function prepareRepo(workdir, input) {
  const src = join(workdir, "src");
  mkdirSync(src, { recursive: true });
  const cloneURL = authenticatedCloneURL(input.clone_url, input.access_token);

  if (!existsSync(join(src, ".git"))) {
    // 部分克隆：只拉提交/树对象，blob 按需获取（checkout/diff 时才拉改动文件）。
    // 对大仓库可把首次拉取从数百 MB 降到几十 MB；服务端不支持 filter 时回退到浅克隆。
    try {
      git(workdir, [
        "clone", "--no-tags", "--no-checkout", "--quiet",
        "--filter=blob:none",
        cloneURL, src,
      ]);
    } catch {
      rmSync(src, { recursive: true, force: true });
      mkdirSync(src, { recursive: true });
      git(workdir, [
        "clone", "--no-tags", "--no-checkout", "--quiet",
        "--depth", "200",
        cloneURL, src,
      ]);
    }
  } else {
    // 先清理上次被强杀残留的 git 锁，否则 fetch/checkout 会因 index.lock exists 失败。
    pruneStaleLocks(join(src, ".git"));
    // 更新 remote（凭据可能轮换）并增量抓取。
    git(src, ["remote", "set-url", "origin", cloneURL]);
    git(src, ["fetch", "--no-tags", "--prune", "--quiet", "--no-recurse-submodules", "origin", "+refs/heads/*:refs/remotes/origin/*"]);
  }

  // 只读硬保证：把 origin 的推送地址指向无效值。fetch/clone 仍用上面的真实地址，
  // 但 agent 即使通过 bash 执行 git push（含 force push）也会立即失败，无法写回远端。
  git(src, ["remote", "set-url", "--push", "origin", "no-push://read-only-review"]);

  // 抓取目标 commit（浅克隆可能尚未包含）；按 sha 抓取在 Gitea/GitHub/GitLab 均支持。
  if (input.commit_sha) {
    try {
      git(src, ["fetch", "--no-tags", "--quiet", "--no-recurse-submodules", "--depth", "200", "origin", input.commit_sha]);
    } catch {
      // 某些服务端不允许按 sha fetch；若前面的 fetch 已拿到可忽略。
    }
    try {
      git(src, ["checkout", "--quiet", "--detach", input.commit_sha]);
      git(src, ["reset", "--hard", "--quiet", input.commit_sha]);
      git(src, ["clean", "-fdx", "--quiet"]);
    } catch (err) {
      // worktree 可能因上次中断/磁盘问题损坏（不止锁文件）。删除后重新浅克隆自愈。
      process.stderr.write(`[warn] checkout 到目标提交失败（${err.message.split("\n")[0]}），删除工作区后重新克隆…\n`);
      rmSync(src, { recursive: true, force: true });
      mkdirSync(src, { recursive: true });
      git(workdir, [
        "clone", "--no-tags", "--no-checkout", "--quiet",
        "--depth", "200", cloneURL, src,
      ]);
      git(src, ["remote", "set-url", "--push", "origin", "no-push://read-only-review"]);
      git(src, ["fetch", "--no-tags", "--quiet", "--no-recurse-submodules", "--depth", "200", "origin", input.commit_sha]);
      git(src, ["checkout", "--quiet", "--detach", input.commit_sha]);
      git(src, ["reset", "--hard", "--quiet", input.commit_sha]);
      git(src, ["clean", "-fdx", "--quiet"]);
    }
  }
  return src;
}

// 在被审仓库准备 codegraph 索引，供 agent 用 `codegraph explore/node` 精确定位符号与调用路径，
// 替代大量盲目的 grep/read，减少上下文检索量与工具调用次数、缩短审查时间。
//
// 索引数据放在 <workdir>/codegraph（随持久 workdir 跨审查复用，增量 sync），src/.codegraph
// 是指向它的相对软链。这样 prepareRepo 里的 `git clean -fdx`（会删未跟踪文件）最多删掉软链本身，
// 不会删掉外链的索引库；本函数每次重建软链，首次 init、之后 sync。
//
// 索引失败不阻断审查（降级回 grep/read），故全程 try/catch 并给 spawnSync 设超时。
function prepareCodeGraph(workdir, src) {
  const dataDir = join(workdir, "codegraph");
  try {
    mkdirSync(dataDir, { recursive: true });
    const link = join(src, ".codegraph");
    try {
      // 已存在且指向正确则不动；否则（被 clean 删除、或是目录/错误链接）重建。
      const st = lstatSync(link);
      if (!st.isSymbolicLink()) rmSync(link, { recursive: true, force: true });
    } catch {
      // 不存在，建软链：src/.codegraph -> ../codegraph
      symlinkSync(join("..", "codegraph"), link, "dir");
    }
    if (!existsSync(join(dataDir, "codegraph.db"))) {
      process.stderr.write(`[stage] 首次建立 codegraph 索引（仅一次，后续审查增量更新）…\n`);
      runCodeGraph(src, ["init", "-f"], 180_000);
    } else {
      runCodeGraph(src, ["sync", "-q"], 60_000);
    }
    process.stderr.write(`[stage] codegraph 索引就绪\n`);
    return true;
  } catch (err) {
    process.stderr.write(`[warn] codegraph 索引不可用（将使用 grep/read 检索）：${(err?.message || err).split("\n")[0]}\n`);
    return false;
  }
}

// 同步执行 codegraph 子命令，关闭守护进程/自动更新/遥测/prompt hook 等 CI 不需要的行为。
function runCodeGraph(cwd, args, timeoutMs) {
  const r = spawnSync("codegraph", args, {
    cwd,
    encoding: "utf8",
    timeout: timeoutMs,
    env: {
      ...process.env,
      CODEGRAPH_NO_DAEMON: "1",
      CODEGRAPH_NO_WATCH: "1",
      CODEGRAPH_NO_UPDATE_CHECK: "1",
      CODEGRAPH_NO_PROMPT_HOOK: "1",
      CODEGRAPH_NO_WATCHDOG: "1",
      CODEGRAPH_NO_INSTALL_REFRESH: "1",
      NO_COLOR: "1",
    },
    maxBuffer: 64 * 1024 * 1024,
  });
  if (r.error) throw r.error;
  if (r.status !== 0) {
    throw new Error(`codegraph ${args.join(" ")} 退出码 ${r.status}：${(r.stderr || r.stdout || "").trim().slice(0, 300)}`);
  }
  return (r.stdout || "").trim();
}

// 读取目标 commit 的真正提交者（git 元数据里的作者，而非推送者/触发者）。
// author 键用 email（同一人稳定唯一，便于服务端按人聚合评分），同时保留 name。
function readCommitAuthor(src, head) {
  try {
    const name = git(src, ["log", "-1", "--format=%an", head]).trim();
    const email = git(src, ["log", "-1", "--format=%ae", head]).trim();
    return { name, email };
  } catch {
    return { name: "", email: "" };
  }
}

// ISO 时间格式化为本地展示串（YYYY-MM-DD HH:mm），解析失败原样返回。
function fmtDate(iso) {
  if (!iso) return "";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  const p = (n) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}`;
}

// 空树 hash：根提交无父提交时作为 diff 基线；传给 git log 时不能拼成 EMPTY_TREE..head。
const EMPTY_TREE = "4b825dc642cb6eb9a060e54bf8d69288fbee4904";

// 读取某 commit 的作者提交时间（ISO 字符串）；失败或空树返回空串。
function safeIsoTime(src, rev) {
  if (!rev || rev === EMPTY_TREE) return "";
  try {
    const unix = Number(git(src, ["log", "-1", "--format=%ct", rev]));
    if (Number.isFinite(unix) && unix > 0) return new Date(unix * 1000).toISOString();
  } catch { /* ignore */ }
  return "";
}

// 把 agent 给出的文件路径归一化为仓库相对路径（去掉 a/ b/ 前缀、开头的 /、反斜杠）。
function normalizeRepoPath(p) {
  if (!p) return "";
  let s = String(p).replace(/\\/g, "/").trim();
  s = s.replace(/^([a-z]:)?\/+/i, ""); // 去掉盘符/绝对路径前缀
  s = s.replace(/^[ab]\//, "");        // git diff 惯用的 a/ b/ 前缀
  return s;
}

// 对 (file, line) 在 head 上跑 git blame，返回最后修改该行的作者 {name,email}。
// 用于把每条 finding 归属到真正写那行代码的人。失败时返回空（该 finding 记为未归属）。
function blameLine(src, head, file, line) {
  const rel = normalizeRepoPath(file);
  if (!rel || !line || line < 1) return { name: "", email: "" };
  try {
    const out = git(src, ["blame", "--line-porcelain", "-L", `${line},${line}`, head, "--", rel], {
      // blame 不应该触发任何钩子/交互
      GIT_TERMINAL_PROMPT: "0",
    });
    let name = "";
    let email = "";
    for (const l of out.split("\n")) {
      if (l.startsWith("author ")) name = l.slice("author ".length).trim();
      else if (l.startsWith("author-mail ")) {
        email = l.slice("author-mail ".length).trim().replace(/^<|>$/g, "");
      }
    }
    return { name, email };
  } catch {
    return { name: "", email: "" };
  }
}

// 将 git --numstat 输出的路径（含重命名格式）归一化为仓库相对路径。
function resolveNumstatPath(raw) {
  let s = String(raw || "").trim();
  const brace = s.match(/^(.*)\{[^}]*=>\s*([^}]*)\}(.*)$/);
  if (brace) s = `${brace[1]}${brace[2]}${brace[3]}`.replace(/\/+/g, "/");
  else if (s.includes(" => ")) s = s.split(" => ").pop().trim();
  return normalizeRepoPath(s);
}

// 统计作者行数时排除锁文件、构建/依赖目录与压缩/sourcemap 产物，避免虚增行数。
function isIgnoredStatFile(file) {
  const p = resolveNumstatPath(file).toLowerCase();
  if (/(^|\/)(node_modules|vendor|dist|build)\//.test(p)) return true;
  if (/(^|\/)(package-lock\.json|pnpm-lock\.yaml|yarn\.lock|go\.sum|cargo\.lock|composer\.lock|poetry\.lock|gemfile\.lock)$/.test(p)) return true;
  if (/\.(min\.(js|css)|map)$/.test(p)) return true;
  return false;
}

// 列出 base..head 区间内沿第一父链的非合并提交参与者（去重，按 email）。
// 纯合并推送时无非合并提交，回退到 head 提交者，避免把被合并分支的历史作者全部拉进来重复发报告。
function listParticipants(src, base, head) {
  const seen = new Map();
  try {
    const range = base && base !== EMPTY_TREE ? `${base}..${head}` : head;
    const out = git(src, ["log", "--no-merges", "--first-parent", "--format=%an%x09%ae", range]);
    for (const line of out.split("\n")) {
      if (!line) continue;
      const tab = line.indexOf("\t");
      const name = tab >= 0 ? line.slice(0, tab) : "";
      const email = (tab >= 0 ? line.slice(tab + 1) : "").trim().toLowerCase();
      if (email && !seen.has(email)) seen.set(email, name.trim());
    }
  } catch {
    /* 忽略：参与者列表缺失只是少拆几份报告 */
  }
  if (seen.size === 0) {
    const a = readCommitAuthor(src, head);
    const email = (a.email || "").trim().toLowerCase();
    if (email) seen.set(email, (a.name || "").trim());
  }
  return [...seen.entries()].map(([email, name]) => ({ name, email }));
}

// 按作者汇总 base..head 内沿第一父链的非合并提交增删行与改动文件数。
// 排除合并提交及第二父分支带入的历史提交、锁文件/构建产物；若传入 allowedFiles（Set），仅统计其中的自写文件。
// 若传入 mergeEditEntries，将其 --cc 冲突解决/手改部分并入同一作者的 stats Map，避免同一文件被重复计数。
function authorDiffStats(src, base, head, allowedFiles = null, mergeEditEntries = null) {
  const stats = new Map();
  try {
    const range = base && base !== EMPTY_TREE ? `${base}..${head}` : head;
    // commit:<email> 行标记作者，随后是该提交的 numstat 行。
    const out = git(src, ["log", "--no-merges", "--first-parent", "--format=commit:%ae", "--numstat", range]);
    let cur = "";
    for (const line of out.split("\n")) {
      if (line.startsWith("commit:")) {
        cur = line.slice("commit:".length).trim().toLowerCase();
        if (cur && !stats.has(cur)) stats.set(cur, { additions: 0, deletions: 0, files: new Set() });
        continue;
      }
      if (!cur || !line.trim()) continue;
      const parts = line.split("\t");
      if (parts.length < 3) continue;
      const add = Number(parts[0]);
      const del = Number(parts[1]);
      const rawFile = parts.slice(2).join("\t");
      if (isIgnoredStatFile(rawFile)) continue;
      const normFile = resolveNumstatPath(rawFile);
      if (allowedFiles && !allowedFiles.has(normFile)) continue;
      const s = stats.get(cur);
      if (!s) continue;
      if (Number.isFinite(add)) s.additions += add;
      if (Number.isFinite(del)) s.deletions += del;
      if (normFile) s.files.add(normFile);
    }
  } catch {
    /* 忽略 */
  }
  if (Array.isArray(mergeEditEntries)) {
    for (const entry of mergeEditEntries) {
      const email = (entry.author?.email || "").trim().toLowerCase();
      if (!email) continue;
      if (!stats.has(email)) stats.set(email, { additions: 0, deletions: 0, files: new Set() });
      const s = stats.get(email);
      s.additions += entry.stats.additions;
      s.deletions += entry.stats.deletions;
      for (const f of entry.stats.files) {
        if (isIgnoredStatFile(f)) continue;
        const normFile = resolveNumstatPath(f);
        if (allowedFiles && !allowedFiles.has(normFile)) continue;
        if (normFile) s.files.add(normFile);
      }
    }
  }
  const out = {};
  for (const [email, s] of stats.entries()) {
    out[email] = { additions: s.additions, deletions: s.deletions, files_changed: s.files.size };
  }
  return out;
}

// 解析合并提交的组合差异（git show --cc）：仅提取合并时解冲突或手工修改的行与文件，
// 干净合并（无冲突、无手工改动）时输出为空，hasEdits 为 false。
function mergeResolutionStats(src, head) {
  const empty = { hasEdits: false, additions: 0, deletions: 0, files: [] };
  let parentCount = 0;
  try {
    const parts = git(src, ["rev-list", "--parents", "-n", "1", head]).split(/\s+/).filter(Boolean);
    parentCount = Math.max(0, parts.length - 1);
  } catch {
    return empty;
  }
  if (parentCount < 2) return empty;

  let out = "";
  try {
    out = git(src, ["show", "--cc", "--format=", head]);
  } catch {
    return empty;
  }
  if (!out || !out.trim()) return empty;

  let curFile = "";
  let inHunk = false;
  let additions = 0;
  let deletions = 0;
  const files = new Set();

  for (const line of out.split("\n")) {
    const diffMatch = line.match(/^diff --(?:cc|combined) (.+)$/);
    if (diffMatch) {
      let rawPath = diffMatch[1].trim();
      if (rawPath.startsWith("\"") && rawPath.endsWith("\"") && rawPath.length >= 2) {
        rawPath = rawPath.slice(1, -1);
      }
      curFile = normalizeRepoPath(rawPath);
      inHunk = false;
      continue;
    }
    if (/^@{2,}\s/.test(line)) {
      inHunk = true;
      continue;
    }
    if (
      line.startsWith("index ") ||
      line.startsWith("--- ") ||
      line.startsWith("+++ ") ||
      line.startsWith("old mode") ||
      line.startsWith("new mode") ||
      line.startsWith("deleted file") ||
      line.startsWith("new file")
    ) {
      inHunk = false;
      continue;
    }
    if (line.startsWith("Binary files ")) {
      if (curFile && !isIgnoredStatFile(curFile)) files.add(curFile);
      continue;
    }
    if (inHunk && curFile && !isIgnoredStatFile(curFile)) {
      if (line.startsWith("\\")) continue;
      const prefix = line.slice(0, parentCount);
      if (prefix.includes("+")) {
        additions++;
        files.add(curFile);
      } else if (prefix.includes("-")) {
        deletions++;
        files.add(curFile);
      }
    }
  }

  return {
    hasEdits: files.size > 0 || additions > 0 || deletions > 0,
    additions,
    deletions,
    files: [...files],
  };
}

// 收集被合并分支独有的提交 SHA（用于复用已审查的 features）与兜底提交标题，最多分别保留 100 / 5 条。
function collectMergedBranchInfo(src, mergeCommits) {
  const commitSet = new Set();
  const subjectSet = new Set();
  for (const msha of mergeCommits) {
    if (commitSet.size >= 100 && subjectSet.size >= 5) break;
    let parents = [];
    try {
      parents = git(src, ["rev-list", "--parents", "-n", "1", msha]).split(/\s+/).filter(Boolean);
    } catch { continue; }
    if (parents.length < 3) continue;
    const p1 = parents[1];
    for (const p2 of parents.slice(2)) {
      if (commitSet.size < 100) {
        try {
          const shas = git(src, ["rev-list", "-n", "100", `${p1}..${p2}`]).split("\n").map((s) => s.trim()).filter(Boolean);
          for (const sha of shas) {
            if (commitSet.size >= 100) break;
            commitSet.add(sha);
          }
        } catch { /* ignore */ }
      }
      if (subjectSet.size < 5) {
        try {
          const subs = git(src, ["log", "--no-merges", "--format=%s", "-n", "5", `${p1}..${p2}`]).split("\n").map((s) => s.trim()).filter(Boolean);
          for (const sub of subs) {
            if (subjectSet.size >= 5) break;
            subjectSet.add(sub);
          }
        } catch { /* ignore */ }
      }
    }
  }
  return { commits: [...commitSet], subjects: [...subjectSet] };
}

// 统计区间内提交数与单笔提交峰值（文件数/新增行/变动行），辅助判断是否为一次性批量导入或批量清理。
function commitBurstStats(src, base, head) {
  let commitCount = 0;
  let maxCommitFiles = 0;
  let maxCommitAdditions = 0;
  let maxCommitChurn = 0;
  try {
    const range = base && base !== EMPTY_TREE ? `${base}..${head}` : head;
    const out = git(src, ["log", "--no-merges", "--first-parent", "--format=commit:%H", "--numstat", range]);
    let curFiles = 0;
    let curAdd = 0;
    let curDel = 0;
    const flush = () => {
      if (commitCount === 0) return;
      if (curFiles > maxCommitFiles) maxCommitFiles = curFiles;
      if (curAdd > maxCommitAdditions) maxCommitAdditions = curAdd;
      const curChurn = curAdd + curDel;
      if (curChurn > maxCommitChurn) maxCommitChurn = curChurn;
    };
    for (const line of out.split("\n")) {
      if (line.startsWith("commit:")) {
        flush();
        commitCount++;
        curFiles = 0;
        curAdd = 0;
        curDel = 0;
        continue;
      }
      if (!commitCount || !line.trim()) continue;
      const parts = line.split("\t");
      if (parts.length < 3) continue;
      const add = Number(parts[0]);
      const del = Number(parts[1]);
      curFiles++;
      if (Number.isFinite(add)) curAdd += add;
      if (Number.isFinite(del)) curDel += del;
    }
    flush();
  } catch {
    /* 忽略：无法读取提交峰值时仍依赖 AI 语义判定 */
  }
  return { commitCount, maxCommitFiles, maxCommitAdditions, maxCommitChurn };
}

// 解析审查护栏：优先用后台配置（input.config.limits），其次环境变量，最后内置默认。
// limits 在 Go 侧已 Normalize，这里再兜底一次以兼容直接调用 pi-agent 的场景。
function resolveLimits(input) {
  const l = input?.config?.limits || {};
  const num = (v, fb) => {
    const n = Number(v);
    return Number.isFinite(n) && n > 0 ? n : fb;
  };
  return {
    windowDays: num(l.window_days, num(process.env.AICR_REVIEW_WINDOW_DAYS, 5)),
    maxFiles: (() => {
      const n = Number(l.max_files ?? process.env.AICR_REVIEW_MAX_FILES ?? 40);
      return Number.isFinite(n) && n >= 0 ? n : 40;
    })(),
    timeoutSec: Math.max(60, num(l.timeout_sec, num(process.env.AICR_REVIEW_TIMEOUT_SEC, 600))),
  };
}

function diffForReview(src, input) {
  const head = input.commit_sha || git(src, ["rev-parse", "HEAD"]);
  // Git 平台在「分支首次推送」时 webhook 的 before 是 40 个 0（表示之前没有该 ref），
  // 全零不是一个真实对象（空树 hash 是 4b825dc…），直接传给 git diff 会报 bad object。
  // 这里把全零/空统一当作「无 base」，下方回退到父提交或空树。
  let base = input.base_sha && !/^0+$/i.test(input.base_sha.trim()) ? input.base_sha.trim() : "";
  if (!base) {
    // 无 base 时取目标提交的第一父提交；首个提交则与空树比较。
    const parents = git(src, ["rev-list", "--parents", "-n", "1", head]).split(/\s+/);
    base = parents.length > 1 ? parents[1] : EMPTY_TREE;
  }

  // 审查窗口固定为「以 head 为基准的最近 N 天」。触发方给的 base 可能很旧
  // （例如长时间未 pull 后一次推送，before..after 跨越很多天），此时把 base
  // 收窄到窗口内最早提交的父提交；窗口内没有更多提交时保持原 base，不扩大范围。
  const limits = resolveLimits(input);
  const windowDays = limits.windowDays;
  let rangeStart = ""; // 实际审查区间的起点提交（用于展示时间区间）
  let narrowed = false;
  if (windowDays > 0 && base !== EMPTY_TREE) {
    const headUnix = Number(git(src, ["log", "-1", "--format=%ct", head]));
    if (Number.isFinite(headUnix) && headUnix > 0) {
      const cutoff = headUnix - windowDays * 24 * 3600;
      // 一次性取出 base..head 内沿第一父链的提交及其提交时间（旧→新），在 JS 里按 cutoff 过滤，
      // 不依赖 git --since 的 approxidate 解析（裸 epoch/相对时间可能被误判）。
      // 必须加 --first-parent：若不加，合并提交会把 base 收窄到第二父分支上的旧提交，
      // 导致后续 --first-parent 统计永远找不到 base 而穿透到仓库根提交。
      const lines = git(src, ["log", "--first-parent", "--reverse", "--format=%H%x09%ct", `${base}..${head}`])
        .split("\n").map((s) => s.trim()).filter(Boolean);
      const commits = lines.map((ln) => {
        const tab = ln.indexOf("\t");
        return { sha: ln.slice(0, tab), t: Number(ln.slice(tab + 1)) };
      }).filter((c) => c.sha && Number.isFinite(c.t));
      if (commits.length > 0) {
        const oldest = commits[0];
        if (oldest.t < cutoff) {
          // 区间跨越超过 N 天：取窗口内最早提交（>= cutoff），以它的父提交为新 base。
          const firstInWindow = commits.find((c) => c.t >= cutoff);
          if (firstInWindow) {
            // 窗口起点提交的父提交作为新 base（根提交无父，回退到空树）。
            const parent = git(src, ["log", "-1", "--format=%P", firstInWindow.sha]).split(/\s+/)[0];
            const newBase = parent || EMPTY_TREE;
            if (newBase && newBase !== base) {
              base = newBase;
              rangeStart = firstInWindow.sha;
              narrowed = true;
            }
          }
        } else {
          // 区间本身就在 N 天内，起点就是最早提交（不扩大、不收窄）。
          rangeStart = oldest.sha;
        }
      }
    }
  }

  const commitAuthor = readCommitAuthor(src, head);
  // 区间首尾提交时间（用于报告展示「提交时间区间」）。
  const headTime = safeIsoTime(src, head);
  const baseTime = rangeStart ? safeIsoTime(src, rangeStart) : "";
  const numstat = git(src, ["diff", "--numstat", base, head]);
  let filesChanged = 0, additions = 0, deletions = 0;
  for (const line of numstat.split("\n")) {
    if (!line.trim()) continue;
    const parts = line.split("\t");
    const a = parts[0], d = parts[1];
    filesChanged++;
    additions += a === "-" ? 0 : Number(a) || 0;
    deletions += d === "-" ? 0 : Number(d) || 0;
  }

  const burst = commitBurstStats(src, base, head);
  const isRootCommit = base === EMPTY_TREE;
  const isPureMerge = !isRootCommit && burst.commitCount === 0;
  let mergeCommits = [];
  if (!isRootCommit) {
    try {
      mergeCommits = git(src, ["rev-list", "--merges", "--first-parent", `${base}..${head}`])
        .split("\n").map((s) => s.trim()).filter(Boolean);
    } catch { mergeCommits = []; }
  }
  const hasMergeInRange = mergeCommits.length > 0;
  const mergeEditEntries = [];
  for (const msha of mergeCommits) {
    const ms = mergeResolutionStats(src, msha);
    if (ms.hasEdits) {
      mergeEditEntries.push({ sha: msha, author: readCommitAuthor(src, msha), stats: ms });
    }
  }
  const mergeEdits = isPureMerge ? mergeResolutionStats(src, head) : null;
  if (isPureMerge && mergeEdits?.hasEdits) {
    filesChanged = mergeEdits.files.length;
    additions = mergeEdits.additions;
    deletions = mergeEdits.deletions;
  } else if (hasMergeInRange && !isPureMerge) {
    // 推送区间同时包含当前分支普通提交与合并提交时，仅统计第一父链普通提交与合并提交的 --cc 手改部分，
    // 避免首尾 `git diff base head` 把被合并分支的历史代码全部算进来。
    const fileSet = new Set();
    let addSum = 0;
    let delSum = 0;
    try {
      const ownNumstat = git(src, ["log", "--no-merges", "--first-parent", "--format=", "--numstat", `${base}..${head}`]);
      for (const line of ownNumstat.split("\n")) {
        if (!line.trim()) continue;
        const parts = line.split("\t");
        if (parts.length < 3) continue;
        const rawFile = parts.slice(2).join("\t");
        const normFile = resolveNumstatPath(rawFile);
        if (normFile) fileSet.add(normFile);
        addSum += parts[0] === "-" ? 0 : Number(parts[0]) || 0;
        delSum += parts[1] === "-" ? 0 : Number(parts[1]) || 0;
      }
    } catch { /* ignore */ }
    for (const entry of mergeEditEntries) {
      addSum += entry.stats.additions;
      delSum += entry.stats.deletions;
      for (const f of entry.stats.files) {
        if (!isIgnoredStatFile(f)) fileSet.add(f);
      }
    }
    filesChanged = fileSet.size;
    additions = addSum;
    deletions = delSum;
  }

  // 文件数上限：仅用于统计与预算提醒，不再预筛或内联文件清单，由 agent 按需探索。
  const maxFiles = limits.maxFiles;
  const filesLimited = maxFiles > 0 && filesChanged > maxFiles;
  const reviewFileCount = filesLimited ? maxFiles : filesChanged;
  const omittedFiles = Math.max(0, filesChanged - reviewFileCount);

  // head 提交标题（commit message 首行）：无 PR 的 push 审查用它作为「做了什么功能」的描述。
  let commitSubject = "";
  try {
    commitSubject = git(src, ["log", "-1", "--format=%s", head]).trim();
  } catch { commitSubject = ""; }

  const mergedBranch = hasMergeInRange ? collectMergedBranchInfo(src, mergeCommits) : { commits: [], subjects: [] };

  return {
    head, base, isRootCommit, isPureMerge, hasMergeInRange, mergeCommits, mergeEditEntries, mergeEdits,
    mergedCommits: mergedBranch.commits, mergedSubjects: mergedBranch.subjects,
    filesChanged, additions, deletions, commitAuthor, commitSubject,
    windowDays, narrowed, rangeStart, rangeStartAt: baseTime, headAt: headTime,
    maxFiles, filesLimited, omittedFiles, reviewFileCount,
    commitCount: burst.commitCount, maxCommitFiles: burst.maxCommitFiles, maxCommitAdditions: burst.maxCommitAdditions, maxCommitChurn: burst.maxCommitChurn,
  };
}

// ---------- Pi 模型配置（每个模型 profile 来自平台 input.llm）----------
function writeModelConfig(home, input) {
  const llm = input.llm;
  if (!llm?.base_url || !llm?.model || !llm?.api_key) {
    throw new Error("input.json 缺少 llm.base_url/model/api_key，请先在「设置 → AI 模型」配置默认模型");
  }
  const models = {
    providers: {
      aicr: {
        baseUrl: llm.base_url,
        api: "openai-completions",
        compat: { supportsDeveloperRole: false, supportsReasoningEffort: false },
        models: [{
          id: llm.model,
          name: llm.model,
          reasoning: false,
          input: ["text"],
          contextWindow: llm.context_window || 64000,
          maxTokens: llm.max_tokens || 4096,
          cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
        }],
      },
    },
  };
  mkdirSync(home, { recursive: true });
  writeFileSync(join(home, "models.json"), JSON.stringify(models, null, 2), { mode: 0o600 });
}

// ---------- 主流程 ----------
async function main() {
  const opts = parseArgs(process.argv);
  const input = JSON.parse(readFileSync(opts.input, "utf8"));
  const workdir = resolve(opts.workdir);
  mkdirSync(workdir, { recursive: true });

  const t0 = Date.now();
  process.stderr.write(`[stage] 准备仓库（clone/fetch 到目标提交）…\n`);
  const src = prepareRepo(workdir, input);
  process.stderr.write(`[stage] 计算 diff 并读取提交作者…\n`);
  const diff = diffForReview(src, input);

  // 若为纯合并提交（无额外非合并提交）且所有被合并父提交（第二父及以后）均已审查过，
  // 直接跳过 codegraph 与大模型审查，避免重复消耗 token 或重复计入统计。
  if (diff.isPureMerge && !diff.mergeEdits?.hasEdits && Array.isArray(input.reviewed_commits) && input.reviewed_commits.length > 0) {
    const reviewedSet = new Set(
      input.reviewed_commits.map((s) => String(s || "").trim().toLowerCase()).filter(Boolean)
    );
    const parents = git(src, ["rev-list", "--parents", "-n", "1", diff.head]).split(/\s+/).filter(Boolean);
    const mergedParents = parents.slice(2);
    if (mergedParents.length > 0 && mergedParents.every((p) => reviewedSet.has(p.toLowerCase()))) {
      const shortList = mergedParents.map((p) => p.slice(0, 8)).join(", ");
      const skipReason = `纯合并提交（被合并分支提交 ${shortList} 已审查），跳过重复审查`;
      process.stderr.write(`[stage] ${skipReason}\n`);
      const skippedReport = {
        skipped: true,
        skip_reason: skipReason,
        summary: skipReason,
        dimensions: {},
        findings: [],
        features: [],
        stats: {
          files_changed: 0,
          additions: 0,
          deletions: 0,
          commit_subject: diff.commitSubject || "",
          change_origin: "copied_import",
        },
        tokens_used: 0,
        truncated: false,
        commit_author: {
          name: diff.commitAuthor.name || "",
          email: diff.commitAuthor.email || "",
        },
        participants: [],
        author_stats: {},
      };
      writeFileSync(opts.output, JSON.stringify(skippedReport, null, 2), { mode: 0o600 });
      return;
    }
  }

  // 准备 codegraph 索引（失败不阻断，降级为 grep/read）；让 agent 精确定位符号与调用关系，减少盲目检索。
  const codegraphReady = prepareCodeGraph(workdir, src);
  // 审查工作量上限：只对比 base..head 这一个提交区间，但实际交给 AI 的文件数已按
  // 「最近改动」抽样（diff.filesLimited）。预算基于抽样后的文件数，避免 AI 无限看下去。
  // 文件数：最少 5 个，最多 15 个，随清单内文件数小幅增长（取 log 缩放，避免线性膨胀）。
  const reviewableFiles = Math.max(0, diff.reviewFileCount || diff.filesChanged);
  const fileBudget = Math.max(5, Math.min(15,
    5 + Math.round(Math.log2(reviewableFiles + 1) * 1.5)));
  // 工具调用预算：每文件约 4~6 次（diff + read + grep 等），加上少量范围探测。
  const toolBudget = fileBudget * 5 + 6;
  const budget = { files: fileBudget, toolCalls: toolBudget };
  // 墙钟硬超时（秒）：到点强制收束提交，保证审查在配置的时限内出结果（默认 600s ≈ 10 分钟）。
  // 与 diffForReview 同源（后台配置优先，环境变量兜底），重复解析开销可忽略。
  const timeoutSec = resolveLimits(input).timeoutSec;
  const span = diff.rangeStartAt && diff.headAt
    ? `（${fmtDate(diff.rangeStartAt)} ~ ${fmtDate(diff.headAt)}）` : "";
  const winNote = diff.narrowed
    ? `；原区间超过 ${diff.windowDays} 天，已收窄到最近 ${diff.windowDays} 天`
    : (diff.windowDays > 0 ? `（窗口 ${diff.windowDays} 天）` : "");
  const limitNote = diff.filesLimited
    ? `；${diff.filesChanged} 个文件超过上限 ${diff.maxFiles}，只审最近改动的 ${diff.reviewFileCount} 个`
    : "";
  process.stderr.write(`[stage] 提交区间就绪：${diff.base.slice(0,10)}..${diff.head.slice(0,10)}${span}${winNote}，${diff.filesChanged} 个文件，+${diff.additions} / -${diff.deletions}${limitNote}；AI 将自行逐文件查看（预算：最多深入 ${budget.files} 个文件、约 ${budget.toolCalls} 次工具调用、墙钟 ${timeoutSec}s）…\n`);

  // 独立的 Pi 配置/会话目录，不污染 /data，也不持久化会话。
  const home = join(workdir, ".pi-home");
  rmSync(home, { recursive: true, force: true });
  mkdirSync(home, { recursive: true });
  writeModelConfig(home, input);

  process.env.PI_SKIP_VERSION_CHECK = "1";
  process.env.PI_OFFLINE = "1";
  process.env.PI_TELEMETRY = "0";
  // 让被 agent 调用的 git 也不走钩子。
  process.env.GIT_CONFIG_COUNT = "1";
  process.env.GIT_CONFIG_KEY_0 = "core.hooksPath";
  process.env.GIT_CONFIG_VALUE_0 = "/dev/null";

  const modelRuntime = await ModelRuntime.create({
    authPath: join(home, "auth.json"),
    modelsPath: join(home, "models.json"),
  });
  await modelRuntime.setRuntimeApiKey("aicr", input.llm.api_key);

  const model = modelRuntime.getModel("aicr", input.llm.model);
  if (!model) throw new Error(`模型未在自定义 provider 中注册：${input.llm.model}`);

  let submitted = null;

  const resourceLoader = new DefaultResourceLoader({
    cwd: src,
    agentDir: home,
    noContextFiles: true,   // 不加载被审仓库内的 AGENTS.md / CLAUDE.md
    additionalSkillPaths: [join(__dirname, "skills")],
    systemPrompt: [
      "你是一名资深代码审查员，在 CI 环境中对已 checkout 的代码提交做只读审查，同时验收功能是否正确完整实现。",
      "你只能使用只读工具（read/grep/find/ls/bash），不要修改代码或执行写入命令。",
      "请自行按需查看改动（先看统计，再逐文件看 diff/上下文），不要一次性输出整个仓库的 diff。",
      "遵循 code-review 技能（/skill:code-review）完成审查，最后调用 submit_report 提交结构化报告。",
      "",
      "硬性要求：",
      "1. 必须且只能调用一次 submit_report，调用后立即结束。",
      "2. findings 的 category 必须取自给定维度 key，severity 只能是 critical | high | medium | low | info（info 不扣分）。",
      "3. 按每个维度评分标准独立打分（0-100），并在 rationale 中说明依据。",
      "4. 只报告真实、可定位的问题，file_path/line 必须准确；覆盖功能/业务逻辑/边界/异常/接口契约问题，不要只报风格。",
      "5. summary 用中文，直白说清具体做了什么（直接以「新增/修改/修复/优化…」开头，禁止以「本次改动/本次提交」开头，禁止写「整体结构清晰」「提升体验」等空话废话）；第一句不超过 40 字说清改动内容，如有关键问题补 1~2 句核心风险，无重要问题到此为止。",
      "6. features 仅列出本次真正新增或明显升级的业务功能/完整需求（0~5 条，大多数提交应留空 []）；零散 bugfix、UI/图标微调、纯子模块指针同步、Merge 提交、纯重构/配置/依赖/文档及 copied_import 一律返回空数组 []；同一功能不要拆成多条；每条含 kind（add=新增 | modify=修改/优化 | fix=修复 | refactor=重构）、title（直白说清做了什么，≤20字，无套话）、可选 detail（只写具体改了哪个模块/逻辑/效果，≤35字，禁废话）、可选 author（git 提交邮箱）。",
      "7. 判断代码来源 change_origin：若为复制/搬运已有项目、首次导入仓库、脚手架/模板生成、第三方代码引入，或批量删除旧目录/拆库移出，填 copied_import（并给简短中文原因 change_origin_reason，features 留空）；若大部分为复制/导入但夹杂少量作者自写/修改文件，填 mixed（并在 authored_files 列出自写/修改的仓库相对路径）；正常新写代码或修复填 new_code。",
    ].join("\n"),
    extensionFactories: [(pi) => {
      pi.registerTool({
        name: "submit_report",
        label: "提交审查报告",
        description: "完成分析后调用，提交本次代码审查的结构化报告。只能调用一次。",
        parameters: Type.Object({
          summary: Type.String({ description: "中文，直接以「新增/修改/修复/优化…」开头（禁用「本次改动/本次提交」），第一句≤40字说清具体做了什么；有关键问题补1~2句核心风险，禁空话废话" }),
          dimensions: Type.Record(Type.String(), Type.Object({
            score: Type.Integer({ minimum: 0, maximum: 100, description: "该维度 0-100 分" }),
            rationale: Type.String({ description: "打分理由" }),
          })),
          findings: Type.Array(Type.Object({
            rule_id: Type.String({ description: "简短规则标识，如 security/sql-injection" }),
            severity: Type.Union([
              Type.Literal("critical"), Type.Literal("high"),
              Type.Literal("medium"), Type.Literal("low"), Type.Literal("info"),
            ]),
            category: Type.String({ description: "所属维度 key，必须命中 dimensions 中的某个 key" }),
            file_path: Type.String(),
            line: Type.Integer({ minimum: 1 }),
            line_end: Type.Optional(Type.Integer({ minimum: 1 })),
            title: Type.String(),
            message: Type.String({ description: "问题说明" }),
            snippet: Type.Optional(Type.String()),
            suggestion: Type.Optional(Type.String({ description: "修改建议" })),
            confidence: Type.Optional(Type.Union([
              Type.Literal("high"), Type.Literal("medium"), Type.Literal("low"),
            ])),
          })),
          strengths: Type.Optional(Type.Array(Type.String())),
          risks: Type.Optional(Type.Array(Type.String())),
          // features 是 AI 看代码后判断的「本次真正新增/升级的业务功能」，平台据此按人统计并跨仓去重。
          features: Type.Array(Type.Object({
            title: Type.String({ description: "直白说清做了什么（中文，≤20字，无套话）；零散 bugfix/UI微调/子模块指针同步/Merge/纯重构/配置/文档不要列入（留空数组 []），同一功能勿拆多条" }),
            kind: Type.Optional(Type.Union([
              Type.Literal("add"),
              Type.Literal("modify"),
              Type.Literal("fix"),
              Type.Literal("refactor"),
            ], { description: "变更类型：add（新增功能）| modify（修改/优化已有功能）| fix（缺陷修复）| refactor（重构/清理）" })),
            detail: Type.Optional(Type.String({ description: "只写具体改了哪个模块/逻辑/效果（≤35字，禁废话），可空" })),
            author: Type.Optional(Type.String({ description: "主要实现者的 git 提交邮箱（用 git log/blame 判断）；无法判断留空" })),
          })),
          change_origin: Type.Optional(Type.Union([
            Type.Literal("new_code"),
            Type.Literal("copied_import"),
            Type.Literal("mixed"),
          ], { description: "代码来源：new_code（正常新写，默认）| copied_import（复制/导入项目、首次建仓批量导入、脚手架生成、批量删除旧目录/拆库移出，不计入作者行数）| mixed（部分复制导入，仅统计 authored_files）" })),
          change_origin_reason: Type.Optional(Type.String({ description: "当 change_origin 为 copied_import 或 mixed 时的简短中文说明" })),
          authored_files: Type.Optional(Type.Array(Type.String(), { description: "仅当 change_origin 为 mixed 时填写：作者实际编写或修改的仓库相对路径列表" })),
          tokens_used: Type.Optional(Type.Integer()),
        }),
        async execute(_id, params) {
          submitted = params;
          return {
            content: [{ type: "text", text: "报告已接收，审查结束。" }],
            details: {},
          };
        },
      });
    }],
  });
  await resourceLoader.reload();

  const ctxWindow = model.contextWindow || 64000;
  const settingsManager = SettingsManager.inMemory({
    compaction: {
      enabled: true,
      reserveTokens: Math.min(16384, Math.floor(ctxWindow * 0.25)),
      keepRecentTokens: Math.min(20000, Math.floor(ctxWindow * 0.35)),
    },
    retry: { enabled: true, maxRetries: 2 },
  });

  const { session } = await createAgentSession({
    cwd: src,
    agentDir: home,
    model,
    thinkingLevel: "off",
    modelRuntime,
    resourceLoader,
    settingsManager,
    // 只读工具集 + 自定义 submit_report（必须显式列出，否则工具不会暴露给模型）。
    tools: ["read", "bash", "grep", "find", "ls", "submit_report"],
    sessionManager: SessionManager.inMemory(src),
  });

  const dimensions = (input.config?.dimensions ?? []);
  const dimText = dimensions.length
    ? dimensions.map((d) =>
        `- key=${d.key}｜名称：${d.label}｜权重：${d.weight}｜评分标准：${d.description}`).join("\n")
    : "（未提供维度配置，请按通用的架构/质量/安全/可维护四个维度，key 分别用 architecture/quality/security/maintainability）";

  const prompt = [
    `# 审查任务`,
    `- 仓库：${input.clone_url}`,
    input.target_ref
      ? `- 分支：${input.source_ref && input.source_ref !== input.target_ref ? `${input.source_ref} → ${input.target_ref}` : input.target_ref}`
      : "",
    `- 待审提交：${diff.head}${diff.isRootCommit ? "（仓库首次提交/根提交）" : ""}`,
    `- 基线：${diff.base}`,
    input.pr ? `- PR：#${input.pr.number} ${input.pr.title}（${input.pr.url}）` : "",
    ``,
    `## 评分维度（findings.category 必须使用这些 key）`,
    dimText,
    ``,
    `## 范围与预算`,
    `- 改动规模：${diff.filesChanged} 个文件，+${diff.additions} / -${diff.deletions}${diff.filesLimited ? `（文件较多，请优先审查核心源码文件，跳过锁文件/生成文件/二进制文件）` : ""}`,
    diff.isPureMerge
      ? (diff.mergeEdits?.hasEdits
          ? `- 合并说明：本次合并提交包含冲突解决/人工修改（${diff.mergeEdits.files.length} 个文件，+${diff.mergeEdits.additions} / -${diff.mergeEdits.deletions}），仅统计合并修改部分，features 请留空 []`
          : `- 合并说明：本次为纯合并提交（无当前分支新增非合并提交），不计入作者行数，features 请留空 []`)
      : (diff.hasMergeInRange
          ? `- 合并说明：本次推送同时包含当前分支普通提交（${diff.commitCount} 笔）与分支合并提交（${diff.mergeCommits.map((s) => s.slice(0, 8)).join(", ")}）；仅审查当前分支普通提交与合并解冲突修改，严禁重复审查被合并分支的历史代码，也不要把被合并分支的历史功能写入 features。`
          : ""),
    diff.commitCount > 0
      ? `- 提交分布：${diff.commitCount} 笔提交${diff.rangeStartAt && diff.headAt ? `（${fmtDate(diff.rangeStartAt)} ~ ${fmtDate(diff.headAt)}）` : ""}，单笔峰值 ${diff.maxCommitFiles} 文件 / 变动 ${diff.maxCommitChurn} 行（+${diff.maxCommitAdditions}）`
      : "",
    `- 预算上限：最多深入 ${budget.files} 个文件、约 ${budget.toolCalls} 次工具调用、墙钟约 ${Math.round(timeoutSec / 60)} 分钟`,
    codegraphReady
      ? `- 代码索引：已就绪，可用 \`codegraph explore/node/callers "<符号>"\` 快速定位定义与调用关系`
      : "",
    ``,
    diff.isPureMerge && diff.mergeEdits?.hasEdits
      ? `本次为含冲突解决/手工修改的合并提交，请先用 \`git show --cc --format= ${diff.head}\` 仅查看合并时人工修改/解冲突的部分（不要重复审查被合并分支的历史代码），再按需用 \`read\`、\`grep\` 核对上下文。`
      : (diff.hasMergeInRange
          ? `本次推送包含分支合并，严禁执行 \`git diff ${diff.base} ${diff.head}\`（会把被合并分支的历史代码全部拉入）。请先用 \`git log --no-merges --first-parent --stat ${diff.base}..${diff.head}\` 查看当前分支普通提交，用 \`git show <sha>\` 查看具体改动；合并提交（${diff.mergeCommits.map((s) => s.slice(0, 8)).join(", ")}）仅用 \`git show --cc --format= <merge_sha>\` 查看解冲突/手工修改部分，再按需用 \`read\`、\`grep\` 核对上下文。`
          : `先用 \`git diff --stat ${diff.base} ${diff.head}\` 了解改动范围，再按需用 \`git diff ${diff.base} ${diff.head} -- <path>\`、\`read\`、\`grep\` 逐文件查看（不要一次性跑全仓库 \`git diff\`）。`),
    `完成或接近预算/时间上限时立即调用 submit_report（别忘了填写 features），未查看的部分不要编造并在 summary 中说明。`,
  ].filter(Boolean).join("\n");

  let lastDelta = "";
  // 记录会话过程中的底层错误（API 报错、上下文溢出压缩失败、自动重试等），
  // 这些事件之前没被订阅，导致失败时只能看到「最后输出为空」，无法定位根因。
  const sessionErrors = [];
  const DEBUG = process.env.PI_AGENT_DEBUG === "1";
  // 工具调用计数：对照 prompt 里给的软预算，超预算时在日志里提示，便于观察审查是否失控。
  let toolCalls = 0;
  let budgetAborted = false;
  let timeoutAborted = false;
  const hardToolLimit = budget.toolCalls * 2;
  // 把工具调用格式化成简洁一行（如 `read src/a.ts`、`bash git diff --stat`），便于实时查看进度。
  function toolSummary(name, args) {
    try {
      const a = args || {};
      if (name === "bash") return (a.command || "").replace(/\s+/g, " ").slice(0, 160);
      if (name === "read") return a.path || a.filePath || "";
      if (name === "grep") return `${a.pattern ? a.pattern + " " : ""}${a.path || ""}`;
      if (name === "find") return a.path || a.startPath || "";
      if (name === "ls") return a.path || "";
      if (name === "submit_report") return "";
      return JSON.stringify(a).slice(0, 120);
    } catch {
      return "";
    }
  }
  // 从工具执行结果（AgentToolResult）提取纯文本输出：优先 content 里的 text 块，
  // 回退 result 本身（字符串/JSON）。用于回显命令执行结果。
  function toolResultText(result) {    try {
      if (result == null) return "";
      if (typeof result === "string") return result.replace(/\s+$/g, "");
      if (Array.isArray(result.content)) {
        const parts = result.content
          .filter((c) => c && c.type === "text" && typeof c.text === "string")
          .map((c) => c.text.replace(/\s+$/g, ""));
        if (parts.length > 0) return parts.filter(Boolean).join("\n");
      }
      if (typeof result === "object") {
        // 兜底：部分工具直接把 {output/stdout/text} 放在 result 上。
        const t = result.output || result.stdout || result.text || result.message;
        if (typeof t === "string") return t.replace(/\s+$/g, "");
      }
    } catch {
      // ignore
    }
    return "";
  }
  // 判断 bash 工具的非零退出是否只是「搜索/查找无命中」这类无害情况。
  // grep/rg/find/ls 等在没找到匹配或路径不存在时会返回非零，但这属于正常探索，
  // 不应在日志里标成红色「执行失败」淹没真正的错误。
  // 返回 true 表示「无害，降级为普通提示」；false 表示真错误，保留 warn。
  function isBenignBashMiss(args, output) {
    try {
      const cmd = String(args?.command || "");
      const argv = cmd.trim().split(/\s+/);
      const head = argv[0];
      const searchCmds = new Set(["grep", "egrep", "fgrep", "rg", "find", "ls", "test", "[", "git"]);
      if (!searchCmds.has(head)) return false;
      if (head === "git") {
        const ok = new Set(["grep", "log", "show-ref", "rev-parse", "diff", "ls-files", "branch", "tag", "cat-file"]);
        if (!ok.has(argv[1] || "")) return false;
      }
      const text = String(output || "").toLowerCase();
      // 退出码 1（无匹配/无输出）且输出里没有真正的错误措辞，视为正常探索。
      if (text.includes("exited with code 1") || text === "" || text === "(no output)") {
        const realErr = /no such file|cannot |can't |not found|permission denied|usage:|unknown option|unrecognized|syntax error|is a directory|command not found|fatal:/;
        return !realErr.test(text);
      }
      return false;
    } catch {
      return false;
    }
  }
  session.subscribe((event) => {
    if (event.type === "message_update" && event.assistantMessageEvent?.type === "text_delta") {
      lastDelta += event.assistantMessageEvent.delta;
      if (DEBUG) process.stderr.write(event.assistantMessageEvent.delta);
    } else if (event.type === "tool_execution_start") {
      // 始终输出工具调用进度（submit_report 单独提示）。
      if (event.toolName === "submit_report") {
        process.stderr.write(`[stage] AI 正在提交审查报告…\n`);
      } else {
        toolCalls++;
        process.stderr.write(`[tool] ${event.toolName} ${toolSummary(event.toolName, event.args)}\n`);
        // 硬性安全网：探索工具调用达到硬上限（软预算的 2 倍）仍未提交，中断当前回合，
        // 由外层 nudge 强制用已掌握的信息提交，避免 AI 无限探索导致审查过久。
        if (toolCalls >= hardToolLimit && !submitted && !budgetAborted) {
          budgetAborted = true;
          process.stderr.write(`[warn] 工具调用已达硬上限 ${hardToolLimit}，强制收束并提交报告\n`);
          session.abort().catch(() => {});
        }
      }
      if (DEBUG) process.stderr.write(`\n[tool→] ${event.toolName} ${JSON.stringify(event.args).slice(0, 300)}\n`);
    } else if (event.type === "tool_execution_end") {
      if (event.toolName === "submit_report") {
        // 收到报告即结束，避免模型继续空转。
        session.abort().catch(() => {});
      } else {
        // 回显工具执行结果（命令的真实输出），截断后按行缩进，形成「命令→结果」滚动。
        const out = toolResultText(event.result);
        if (event.isError) {
          // 搜索类命令无命中退出码 1 是正常现象，不标红，仅给一行提示，避免淹没真错误。
          if (event.toolName === "bash" && isBenignBashMiss(event.args, out)) {
            process.stderr.write(`[info] 搜索无命中（退出码 1，无匹配）\n`);
          } else {
            process.stderr.write(`[warn] 工具 ${event.toolName} 执行失败\n`);
          }
        }
        if (out) {
          const MAX = 4000; // 单条结果最多回显 4KB，避免大文件读取刷屏/撑爆日志表
          const body = out.length > MAX ? out.slice(0, MAX) + "\n…[结果已截断]" : out;
          for (const ln of body.split("\n")) process.stderr.write(`  │ ${ln}\n`);
        }
      }
      if (DEBUG) process.stderr.write(`[tool←] ${event.toolName} error=${event.isError}\n`);
    } else if (event.type === "auto_retry_start") {
      // 底层 LLM 调用出错（限流/过载/5xx）正在自动重试
      const msg = `[warn] LLM 调用失败，自动重试（${event.attempt}/${event.maxAttempts}）：${event.errorMessage}`;
      process.stderr.write(msg + "\n");
      sessionErrors.push(event.errorMessage);
    } else if (event.type === "auto_retry_end" && !event.success) {
      const msg = `[warn] LLM 自动重试结束，仍未成功：${event.finalError || "未知错误"}`;
      process.stderr.write(msg + "\n");
      sessionErrors.push(event.finalError || "unknown");
    } else if (event.type === "compaction_start") {
      process.stderr.write(`[warn] 上下文较长，正在压缩（reason=${event.reason}）…\n`);
    } else if (event.type === "compaction_end") {
      if (event.errorMessage) {
        process.stderr.write(`[warn] 上下文压缩失败：${event.errorMessage}\n`);
        sessionErrors.push(event.errorMessage);
      } else if (!event.aborted) {
        process.stderr.write(`[stage] 上下文自动压缩完成（reason=${event.reason}，压缩前约 ${event.result?.tokensBefore ?? "?"} tokens）\n`);
      }
    } else if (event.type === "warning") {
      const m = event.message || event.warning || "";
      if (m) process.stderr.write(`[warn] ${m}\n`);
    } else if (event.type === "error" || event.type === "session_error" || event.type === "request_error") {
      // 兜底：不同 SDK 版本对 LLM 请求失败/流式中断的事件名不统一，
      // 之前只监听 auto_retry_* 会漏掉「首轮就失败、未触发重试」的情况，
      // 表现为「模型未产生任何文本输出」却看不到根因。
      const msg = event.error?.message || event.message || event.errorMessage || JSON.stringify(event);
      if (msg) {
        process.stderr.write(`[error] 会话底层错误（${event.type}）：${String(msg).slice(0, 800)}\n`);
        sessionErrors.push(String(msg));
      }
    }
  });

  // 墙钟硬超时：到点强制 abort 当前回合，让下面的循环用「超时收束」提示让 AI
  // 立即凭已掌握内容提交报告。保证整个审查最多约 timeoutSec 秒出结果。
  let urgentNudge = "";
  const timeoutHandle = setTimeout(() => {
    if (submitted) return;
    timeoutAborted = true;
    urgentNudge = `审查已达到墙钟时间上限（约 ${Math.round(timeoutSec / 60)} 分钟），必须立即结束。不要做任何新的探索，直接用你已经查看过的代码和信息调用 submit_report 提交报告；没看全的部分不要编造，在 summary 中说明本次因时间限制为抽样/部分审查。`;
    process.stderr.write(`[warn] 审查达到墙钟超时 ${timeoutSec}s，强制收束并提交报告\n`);
    session.abort().catch(() => {});
  }, timeoutSec * 1000);
  // 提交后立即清掉定时器，避免它在收尾阶段误触发。
  const clearTimer = () => { if (timeoutHandle) clearTimeout(timeoutHandle); };

  // 模型有时在工具探索后结束回合却忘了提交报告；回合结束后若未提交，
  // 强提醒一次再跑一轮，最多两轮，避免偶发的"未提交"失败。
  // 若因触达工具调用硬上限被 abort，直接进入收束提示。
  const nudges = [
    "你还没有调用 submit_report。请立即根据已分析的内容调用 submit_report 提交结构化报告，不要再做其他探索。",
    "仍未收到 submit_report。请现在就调用它，summary/dimensions/findings 按你已掌握的信息填写（可空数组），这是本次任务的唯一结束方式。",
  ];
  if (budgetAborted) {
    urgentNudge = "工具调用已达上限，必须停止探索。立即用你已经查看过的文件和信息调用 submit_report 提交报告，不要再调用任何 bash/read/grep/find/ls；没看全的文件不要编造，在 summary 中说明本次为抽样审查。";
  }
  for (let round = 0; round <= nudges.length && !submitted; round++) {
    const text = round === 0 ? prompt : (urgentNudge || nudges[round - 1]);
    try {
      await session.prompt(text);
    } catch (err) {
      // abort 会让 prompt reject；只要已拿到报告就视为正常。
      if (submitted) break;
      // 记录真实的 reject 原因（首轮 API 失败曾被这里吞掉，只露出"未产生文本"）。
      const reason = err?.message || String(err);
      if (reason && !/abort/i.test(reason)) {
        process.stderr.write(`[warn] 第 ${round + 1} 轮 prompt 失败：${reason.slice(0, 800)}\n`);
        sessionErrors.push(reason);
      }
      if (round >= nudges.length) throw err;
    }
  }
  clearTimer();
  const sessionTokens = session.getSessionStats()?.tokens?.total || 0;
  session.dispose();

  if (!submitted) {
    const tail = lastDelta.trim().slice(-500) || "(模型未产生任何文本输出)";
    const errs = sessionErrors.length ? `\n会话期间的底层错误：\n- ${[...new Set(sessionErrors)].slice(-5).join("\n- ")}` : "";
    throw new Error(`agent 未调用 submit_report，未能生成审查报告。最后输出：${tail}${errs}`);
  }

  // 多作者归属：AI 只审一次整个区间。现在用 git blame 把每条 finding 定位到最后修改
  // 该行的作者（email 为稳定键），服务端据此为每位参与者各生成一份报告与评分。
  const findings = submitted.findings ?? [];
  if (findings.length > 0) {
    process.stderr.write(`[stage] 用 git blame 归属 ${findings.length} 条问题到作者…\n`);
    for (const f of findings) {
      const a = blameLine(src, diff.head, f.file_path, f.line);
      f.author = a.email ? a.email.trim().toLowerCase() : "";
      f.author_name = a.name || "";
    }
  }
  const participants = listParticipants(src, diff.base, diff.head);
  // 判定代码来源：优先使用 AI 判定；若未返回且是大规模首次提交，则保守兜底为 copied_import。
  const validOrigins = new Set(["new_code", "copied_import", "mixed"]);
  let changeOrigin = validOrigins.has(submitted.change_origin) ? submitted.change_origin : "";
  let changeOriginReason = typeof submitted.change_origin_reason === "string" ? submitted.change_origin_reason.trim() : "";
  if (!changeOrigin) {
    if (diff.isRootCommit && (diff.filesChanged >= 10 || diff.additions >= 500)) {
      changeOrigin = "copied_import";
      if (!changeOriginReason) changeOriginReason = "仓库首次提交批量导入，不计入作者行数";
    } else if (diff.maxCommitFiles >= 300 && diff.maxCommitChurn >= 50000) {
      changeOrigin = "copied_import";
      if (!changeOriginReason) changeOriginReason = "单笔提交批量导入或清理超大代码库，不计入作者行数";
    } else {
      changeOrigin = "new_code";
    }
  }
  let authorStats = {};
  if (diff.isPureMerge) {
    if (diff.mergeEdits?.hasEdits) {
      const mergerEmail = (diff.commitAuthor?.email || "").trim().toLowerCase();
      authorStats = mergerEmail ? {
        [mergerEmail]: {
          additions: diff.mergeEdits.additions,
          deletions: diff.mergeEdits.deletions,
          files_changed: diff.mergeEdits.files.length,
        },
      } : {};
      process.stderr.write(`[stage] 本次为含冲突解决/手工修改的合并提交，仅计入合并修改部分（${diff.mergeEdits.files.length} 文件，+${diff.mergeEdits.additions}/-${diff.mergeEdits.deletions}）\n`);
    } else {
      authorStats = {};
      process.stderr.write(`[stage] 本次为纯合并提交（无当前分支新增非合并提交），不计入作者行数\n`);
    }
  } else if (changeOrigin === "copied_import") {
    authorStats = {};
    process.stderr.write(`[stage] 判定为复制/导入代码（${changeOriginReason || "copied_import"}），不计入作者行数\n`);
  } else if (changeOrigin === "mixed") {
    const allowedSet = new Set(
      (Array.isArray(submitted.authored_files) ? submitted.authored_files : [])
        .map((p) => normalizeRepoPath(p))
        .filter(Boolean)
    );
    authorStats = allowedSet.size > 0 ? authorDiffStats(src, diff.base, diff.head, allowedSet) : {};
    process.stderr.write(`[stage] 判定为混合代码（${changeOriginReason || "mixed"}），仅统计 ${allowedSet.size} 个自写文件\n`);
  } else {
    const mergeEntries = diff.hasMergeInRange && Array.isArray(diff.mergeEditEntries) && diff.mergeEditEntries.length > 0
      ? diff.mergeEditEntries
      : null;
    authorStats = authorDiffStats(src, diff.base, diff.head, null, mergeEntries);
    if (mergeEntries) {
      process.stderr.write(`[stage] 本次推送含 ${mergeEntries.length} 笔带手工修改的合并提交，已将 --cc 修改部分计入对应合并人\n`);
    }
  }
  const features = (diff.isPureMerge || changeOrigin === "copied_import")
    ? []
    : (Array.isArray(submitted.features) ? submitted.features : []);
  if (participants.length > 0) {
    process.stderr.write(`[stage] 本次区间涉及 ${participants.length} 位作者：${participants.map(p => p.name || p.email).join(", ")}\n`);
  }

  const report = {
    summary: submitted.summary,
    dimensions: submitted.dimensions,
    findings,
    strengths: submitted.strengths ?? [],
    risks: submitted.risks ?? [],
    // AI 看代码判断的功能/工作项清单（平台按人统计功能数、生成工作日报）。
    features,
    stats: {
      files_changed: diff.filesChanged,
      additions: diff.additions,
      deletions: diff.deletions,
      // 实际审查的提交时间区间（base 可能被 N 天窗口收窄）。
      range_base: diff.base,
      range_start_at: diff.rangeStartAt || "",
      range_end_at: diff.headAt || "",
      window_days: diff.windowDays,
      range_narrowed: diff.narrowed,
      // head 提交标题，供平台生成工作日报（无 PR 标题时作为功能描述）。
      commit_subject: diff.commitSubject || "",
      // 文件数抽样：超过上限时只把最近改动的一批交给 AI。
      max_files: diff.maxFiles,
      files_limited: diff.filesLimited,
      reviewed_files: diff.reviewFileCount,
      omitted_files: diff.omittedFiles,
      // 是否因墙钟超时被强制收束。
      timed_out: timeoutAborted,
      // 代码来源判定：new_code | copied_import | mixed
      change_origin: changeOrigin,
      change_origin_reason: changeOriginReason,
      // 本次审查区间是否包含合并提交（含纯合并与混合推送）。
      is_merge: Boolean(diff.isPureMerge || diff.hasMergeInRange),
    },
    tokens_used: sessionTokens || submitted.tokens_used || 0,
    // 适配层不再内联/截断 diff，agent 可自行查看完整提交区间，故恒为 false。
    truncated: false,
    // 被审 commit 的真正作者（取自 git 元数据），供服务端按人聚合评分。
    commit_author: {
      name: diff.commitAuthor.name || "",
      email: diff.commitAuthor.email || "",
    },
    // 多作者拆分所需：区间参与者 + 每条 finding 的 blame 作者 + 各作者增删统计。
    participants,
    author_stats: authorStats,
    // 合并提交带入的被合并分支提交 SHA 与兜底标题（供 Go 侧复用已审 features 展示，不计入完成功能）。
    merged_commits: diff.mergedCommits || [],
    merged_subjects: diff.mergedSubjects || [],
  };
  writeFileSync(opts.output, JSON.stringify(report, null, 2), { mode: 0o600 });

  const ms = Date.now() - t0;
  process.stderr.write(`[pi-agent] review done in ${ms}ms, findings=${report.findings.length}\n`);
}

main().catch((err) => {
  process.stderr.write(`[pi-agent] ${err?.stack || err?.message || err}\n`);
  process.exit(1);
});
