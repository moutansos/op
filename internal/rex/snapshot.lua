-- Lists every Rex session and its terminals in one CLI call. rex.args.details
-- also reads each terminal's processes, program status, and visible screen.
local terminal = "com.superlogical.terminal"
local details = rex.args and rex.args.details

local listed, err = rex.call("session.list")
if err ~= nil then error(err, 0) end

local attached = {}
local connected = rex.call("client.list")
for _, client in ipairs((connected or {}).clients or {}) do
  if client.info and client.info.kind == "app" then
    for _, id in ipairs(client.session_ids or {}) do attached[id] = true end
  end
end

local sessions = {}
for _, entry in ipairs(listed.sessions or {}) do
  local id = entry.session_id
  rex.call("session.attach", { session_id = id })
  -- A session that closed after it was listed has no view, so it is left out.
  local view = rex.call("session.view", { session_id = id })
  if view then
    local windows = {}
    for _, window in ipairs(view.windows or {}) do
      local panes = {}
      for _, layer in ipairs(window.layers or {}) do
        for _, block in ipairs(layer.blocks or {}) do
          if block.creator_name == terminal then
            local pane = {
              id = block.block_id,
              label = block.label,
              remote = block.host ~= nil,
              active = block.block_id == window.focused_block_id,
            }
            local handle = details and rex.block(block.block_id)
            if handle then
              pane.process = handle:process{}
              pane.records = (handle:program_status{} or {}).records
              local screen = handle:format{ area = { from = { tag = "active", x = 0, y = 0 } }, trim = true }
              pane.screen = screen and screen.content
            end
            panes[#panes + 1] = pane
          end
        end
      end
      windows[#windows + 1] = {
        id = window.window_id,
        label = window.label,
        active = window.window_id == view.active_window_id,
        panes = panes,
      }
    end
    sessions[#sessions + 1] = { id = id, label = entry.label, attached = attached[id] or false, windows = windows }
  end
end
return { sessions = sessions }
