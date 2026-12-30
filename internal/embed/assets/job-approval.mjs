// jailoc PermissionRequest hook for Claude Code: approves the read-only
// inspections of the job directory that Claude Code still asks about in
// bypassPermissions mode, and nothing else. It only parses the command and
// never runs it; any doubt prints nothing, so Claude Code asks as usual.
//
// Approved commands match one of these forms in full:
//   cd $CLAUDE_JOB_DIR/tmp/<dir>[/<dir>...] && pwd
//   cd $CLAUDE_JOB_DIR/tmp/<dir>[/<dir>...] && sed -n <N>[,<M>]p <file> [| cut -c1-<K>]
import { readFileSync, realpathSync, statSync } from "node:fs";
import { posix } from "node:path";

const NAME = "[A-Za-z0-9][A-Za-z0-9_-]*(?:\\.[A-Za-z0-9_-]+)*";
const REL = `${NAME}(?:/${NAME})*`;
const DIR = new RegExp(`^cd \\$CLAUDE_JOB_DIR/tmp/(${REL}) && `);
const PWD = /^pwd$/;
const SED = new RegExp(`^sed -n [0-9]{1,6}(?:,[0-9]{1,6})?p (${REL})(?: \\| cut -c1-[0-9]{1,4})?$`);

// jobDir returns the job directory of the environment, or undefined when it
// is not a plain normalized absolute path that needs no quoting in a shell.
function jobDir() {
  const dir = process.env.CLAUDE_JOB_DIR;
  if (typeof dir !== "string" || !/^\/[A-Za-z0-9._\/-]+$/.test(dir)) return undefined;
  if (dir.length > 1024 || posix.normalize(dir) !== dir || dir.endsWith("/")) return undefined;
  return dir;
}

// inside reports whether path, resolved through symlinks, is below root.
function inside(root, path, want) {
  try {
    const real = realpathSync(path);
    if (!real.startsWith(root + "/")) return false;
    const stat = statSync(real);
    return want === "dir" ? stat.isDirectory() : stat.isFile();
  } catch {
    return false;
  }
}

function approves(session) {
  if (session?.hook_event_name !== "PermissionRequest") return false;
  if (session.tool_name !== "Bash" || session.permission_mode !== "bypassPermissions") return false;
  if (process.env.JAILOC_CLAUDE_APPROVE_JOB_READS !== "1") return false;
  const command = session.tool_input?.command;
  const dir = jobDir();
  if (typeof command !== "string" || command.length > 2048 || dir === undefined) return false;

  const cd = DIR.exec(command);
  if (!cd) return false;
  const rest = command.slice(cd[0].length);
  const root = realpathSync(dir);
  const target = posix.join(dir, "tmp", cd[1]);
  if (!inside(root, target, "dir")) return false;
  if (PWD.test(rest)) return true;
  const sed = SED.exec(rest);
  return sed !== null && inside(root, posix.join(target, sed[1]), "file");
}

try {
  if (approves(JSON.parse(readFileSync(0, "utf8")))) {
    process.stdout.write(
      JSON.stringify({ hookSpecificOutput: { hookEventName: "PermissionRequest", decision: { behavior: "allow" } } }) + "\n",
    );
  }
} catch {
  // Fail closed: no decision, Claude Code asks.
}
