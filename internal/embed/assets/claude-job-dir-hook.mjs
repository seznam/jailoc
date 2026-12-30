// jailoc PreToolUse hook of Claude Code for Bash: expands a leading
// `cd $CLAUDE_JOB_DIR/... && ...` to the absolute path of the runtime
// CLAUDE_JOB_DIR before permission evaluation. In bypassPermissions mode it rewrites only
// that one leading `cd` with a strict literal path, never evaluates anything
// and gives no permission decision. Any other input passes through untouched.
import { readFileSync } from "node:fs";

// A path made of plain segments only: nothing a shell would expand or split.
const SAFE_SEGMENT = /^[A-Za-z0-9._-]+$/;

function isSafeSegment(segment) {
  return SAFE_SEGMENT.test(segment) && segment !== "." && segment !== "..";
}

function isSafeAbsolutePath(path) {
  return typeof path === "string" && path.startsWith("/") && path.slice(1).split("/").every(isSafeSegment);
}

// cd $VAR/seg, cd ${VAR}/seg or the double-quoted forms, followed by `&&`.
const LEADING_CD = /^(\s*cd[ \t]+)(")?\$(?:\{CLAUDE_JOB_DIR\}|CLAUDE_JOB_DIR)((?:\/[A-Za-z0-9._-]+)*)\2([ \t]*&&)/;

// expandJobDir returns the command with its leading cd expanded, or undefined
// when the command does not start with a supported cd or the paths are unsafe.
function expandJobDir(command, jobDir) {
  if (!isSafeAbsolutePath(jobDir)) return undefined;
  const match = LEADING_CD.exec(command);
  if (!match) return undefined;
  const [whole, cd, quote = "", suffix, and] = match;
  if (!suffix.split("/").slice(1).every(isSafeSegment)) return undefined;
  return `${cd}${quote}${jobDir}${suffix}${quote}${and}${command.slice(whole.length)}`;
}

// updatedInputFor returns the hook output for the hook input, or undefined to
// leave the tool call as it is.
function updatedInputFor(hookInput, jobDir) {
  if (hookInput?.hook_event_name !== "PreToolUse") return undefined;
  if (hookInput.permission_mode !== "bypassPermissions" || hookInput.tool_name !== "Bash") return undefined;
  const toolInput = hookInput.tool_input;
  if (typeof toolInput?.command !== "string") return undefined;
  const command = expandJobDir(toolInput.command, jobDir);
  if (command === undefined) return undefined;
  return { hookSpecificOutput: { hookEventName: "PreToolUse", updatedInput: { ...toolInput, command } } };
}

function main() {
  let hookInput;
  try {
    hookInput = JSON.parse(readFileSync(0, "utf8"));
  } catch {
    return;
  }
  const output = updatedInputFor(hookInput, process.env.CLAUDE_JOB_DIR);
  if (output) process.stdout.write(JSON.stringify(output) + "\n");
}

main();
