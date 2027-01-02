local function conditionByType(conds, typ)
  if conds == nil then
    return nil
  end
  for _, c in ipairs(conds) do
    if c.type == typ then
      return c
    end
  end
  return nil
end

local function typesOf(statusItems, pick)
  local seen, out = {}, {}
  for _, it in ipairs(statusItems) do
    local conds = nil
    if it.status ~= nil then
      conds = pick(it.status)
    end
    if conds ~= nil then
      for _, c in ipairs(conds) do
        if c.type ~= nil and not seen[c.type] then
          seen[c.type] = true
          out[#out + 1] = c.type
        end
      end
    end
  end
  return out
end

local function countBefore(before, typ)
  if before == nil or before.status ~= "True" or before.message == nil then
    return nil
  end
  return tonumber(string.match(before.message, "^" .. typ .. " on (%d+) of %d+ clusters"))
end

local function aggregateCondition(statusItems, pick, typ, before)
  local total = #statusItems
  local waiting, falses = {}, {}
  local first, latest = nil, nil
  for _, it in ipairs(statusItems) do
    local c = nil
    if it.status ~= nil then
      c = conditionByType(pick(it.status), typ)
    end
    if c ~= nil and c.lastTransitionTime ~= nil and (latest == nil or c.lastTransitionTime > latest) then
      latest = c.lastTransitionTime
    end
    if c == nil or c.status == nil or c.status == "Unknown" then
      waiting[#waiting + 1] = it.clusterName
    else
      if first == nil then
        first = c
      end
      if c.status ~= "True" then
        falses[#falses + 1] = { cluster = it.clusterName, cond = c }
      end
    end
  end
  local out = { type = typ, lastTransitionTime = latest or "1970-01-01T00:00:00Z" }
  if first ~= nil then
    out.observedGeneration = first.observedGeneration
  end
  if #falses > 0 then
    out.status = "False"
    out.reason = falses[1].cond.reason
    local msg = falses[1].cluster .. ": " .. (falses[1].cond.message or "")
    if #falses > 1 then
      local others = {}
      for i = 2, #falses do
        others[#others + 1] = falses[i].cluster
      end
      msg = msg .. " (also " .. table.concat(others, ", ") .. ")"
    end
    out.message = msg
  elseif #waiting > 0 then
    local ready, readyBefore = total - #waiting, countBefore(before, typ)
    if readyBefore ~= nil and readyBefore > 0 and ready >= readyBefore then
      out.status = "True"
      out.reason = first.reason
      out.message = typ .. " on " .. ready .. " of " .. total .. " clusters, waiting on " .. table.concat(waiting, ", ")
    else
      out.status = "Unknown"
      out.reason = "Pending"
      out.message = "Waiting on " .. table.concat(waiting, ", ")
    end
  else
    out.status = "True"
    out.reason = first.reason
    out.message = typ .. " on " .. total .. " of " .. total .. " clusters"
  end
  return out
end

local function aggregateConditions(statusItems, pick, before)
  local out = {}
  for _, typ in ipairs(typesOf(statusItems, pick)) do
    out[#out + 1] = aggregateCondition(statusItems, pick, typ, conditionByType(before, typ))
  end
  return out
end

local function firstWith(statusItems, pick)
  for _, it in ipairs(statusItems) do
    if it.status ~= nil then
      local v = pick(it.status)
      if v ~= nil then
        return v
      end
    end
  end
  return nil
end
