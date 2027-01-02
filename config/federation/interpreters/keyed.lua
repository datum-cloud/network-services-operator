local function refKey(ref, controllerName)
  if ref == nil then
    ref = {}
  end
  local parts = { controllerName or "", ref.group or "", ref.kind or "", ref.namespace or "", ref.name or "", ref.sectionName or "" }
  if ref.port ~= nil then
    parts[#parts + 1] = tostring(ref.port)
  else
    parts[#parts + 1] = ""
  end
  return table.concat(parts, "|")
end

local function aggregateKeyed(desiredObj, statusItems, field, refField)
  local function entryWithKey(s, key)
    if s[field] == nil then
      return nil
    end
    for _, e in ipairs(s[field]) do
      if refKey(e[refField], e.controllerName) == key then
        return e
      end
    end
    return nil
  end

  local keys, seen = {}, {}
  for _, it in ipairs(statusItems) do
    if it.status ~= nil and it.status[field] ~= nil then
      for _, e in ipairs(it.status[field]) do
        local key = refKey(e[refField], e.controllerName)
        if not seen[key] then
          seen[key] = true
          keys[#keys + 1] = key
        end
      end
    end
  end

  local out = {}
  for _, key in ipairs(keys) do
    local base = firstWith(statusItems, function(s)
      return entryWithKey(s, key)
    end)
    local entry = { controllerName = base.controllerName }
    entry[refField] = base[refField]
    local before = entryWithKey(desiredObj.status, key) or {}
    entry.conditions = aggregateConditions(statusItems, function(s)
      local e = entryWithKey(s, key)
      if e == nil then
        return nil
      end
      return e.conditions
    end, before.conditions)
    out[#out + 1] = entry
  end
  return out
end
