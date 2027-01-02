local function module(name, args)
  components[name] = { "libwireplumber-module-" .. name, type = "module", args = args }
end
local function script(name, args)
  components[name] = { name .. ".lua", type = "script/lua", args = args }
end
components = {}
module("metadata")
module("default-nodes", { ["use-persistent-storage"] = false })
module("default-nodes-api")
module("mixer-api")
module("si-node")
module("si-audio-adapter")
module("si-standard-link")
module("si-audio-endpoint")
script("access/access-default", { rules = {} })
script("suspend-node")
script("create-item", {})
script("policy-node", { move = true, follow = true })
