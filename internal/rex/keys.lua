-- Written by "op rex install-keys", which replaces this whole file when it runs
-- again. Put your own bindings in init.lua.
local op = @OP@

-- Runs op in a floating window over the focused terminal, in its directory. The
-- window closes when op exits.
local function popup(key, ...)
  local command = { op, ... }
  rex.bind(key, function(ctx)
    local process = ctx.block_id and rex.block(ctx.block_id):process{}
    local shown = process and (process.foreground or process.child)
    local _, err = rex.session.new_layer{
      bounds = { 0.1, 0.1, 0.8, 0.8 },
      focus = true,
      layout = rex.layout.block{
        flavor = "com.superlogical.terminal.shell",
        options = { command = command, shell = "none", cwd = shown and shown.cwd },
      },
    }
    if err ~= nil then error(err, 0) end
    return true
  end)
end

popup("ctrl+b>shift+p", "projects", "--select", "--popup")
popup("ctrl+b>shift+r", "pr")
