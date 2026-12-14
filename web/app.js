(() => {
  "use strict";

  const encoder = new TextEncoder();
  const signedHeaders = "host;x-amz-content-sha256;x-amz-date";
  const emptyPayloadHash = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855";
  const state = {
    accessKey: "",
    secretKey: "",
    region: "",
    bucket: "",
    prefix: "",
    selectedKeys: new Set(),
    versioning: "",
    showVersions: false,
  };

  const loginPanel = document.querySelector("#login-panel");
  const consolePanel = document.querySelector("#console-panel");
  const loginForm = document.querySelector("#login-form");
  const loginStatus = document.querySelector("#login-status");
  const appStatus = document.querySelector("#app-status");
  const bucketList = document.querySelector("#bucket-list");
  const objectsPanel = document.querySelector("#objects-panel");
  const objectList = document.querySelector("#object-list");

  function setStatus(element, message, kind = "") {
    element.textContent = message;
    element.dataset.kind = kind;
  }

  function hex(bytes) {
    return Array.from(new Uint8Array(bytes), (byte) => byte.toString(16).padStart(2, "0")).join("");
  }

  async function sha256Hex(value) {
    return hex(await crypto.subtle.digest("SHA-256", value));
  }

  async function hmac(key, value) {
    const cryptoKey = await crypto.subtle.importKey(
      "raw",
      key,
      { name: "HMAC", hash: "SHA-256" },
      false,
      ["sign"],
    );
    return new Uint8Array(await crypto.subtle.sign("HMAC", cryptoKey, encoder.encode(value)));
  }

  async function signingKey(secret, date, region) {
    const dateKey = await hmac(encoder.encode(`AWS4${secret}`), date);
    const regionKey = await hmac(dateKey, region);
    const serviceKey = await hmac(regionKey, "s3");
    return hmac(serviceKey, "aws4_request");
  }

  function awsEncode(value) {
    return encodeURIComponent(value)
      .replace(/[!'()*]/g, (char) => `%${char.charCodeAt(0).toString(16).toUpperCase()}`)
      .replace(/%[0-9a-f]{2}/g, (escape) => escape.toUpperCase());
  }

  function canonicalQuery(pairs) {
    const encoded = pairs.map(([key, value]) => [awsEncode(key), awsEncode(value)]);
    encoded.sort(([keyA, valueA], [keyB, valueB]) => {
      if (keyA !== keyB) {
        return keyA < keyB ? -1 : 1;
      }
      return valueA === valueB ? 0 : valueA < valueB ? -1 : 1;
    });
    return encoded
      .map(([key, value]) => `${key}=${value}`)
      .join("&");
  }

  function bucketPath(bucket) {
    return `/${awsEncode(bucket)}`;
  }

  function objectPath(bucket, key) {
    return `${bucketPath(bucket)}/${key.split("/").map(awsEncode).join("/")}`;
  }

  async function signedRequest(method, path, queryPairs = [], body = null, contentType = "") {
    if (!state.accessKey || !state.secretKey) {
      throw new Error("Sign in before making requests.");
    }
    const date = new Date().toISOString().replace(/[:-]|\.\d{3}/g, "");
    const dateStamp = date.slice(0, 8);
    const payloadHash = body === null ? emptyPayloadHash : "UNSIGNED-PAYLOAD";
    const query = canonicalQuery(queryPairs);
    const canonicalHeaders = [
      `host:${location.host}`,
      `x-amz-content-sha256:${payloadHash}`,
      `x-amz-date:${date}`,
      "",
    ].join("\n");
    const scope = `${dateStamp}/${state.region}/s3/aws4_request`;
    const canonicalRequest = [
      method,
      path,
      query,
      canonicalHeaders,
      signedHeaders,
      payloadHash,
    ].join("\n");
    const requestHash = await sha256Hex(encoder.encode(canonicalRequest));
    const stringToSign = `AWS4-HMAC-SHA256\n${date}\n${scope}\n${requestHash}`;
    const key = await signingKey(state.secretKey, dateStamp, state.region);
    const signature = hex(await hmac(key, stringToSign));
    const headers = {
      "X-Amz-Date": date,
      "X-Amz-Content-Sha256": payloadHash,
      Authorization: `AWS4-HMAC-SHA256 Credential=${state.accessKey}/${scope}, SignedHeaders=${signedHeaders}, Signature=${signature}`,
    };
    if (contentType) {
      headers["Content-Type"] = contentType;
    }

    const url = `${location.origin}${path}${query ? `?${query}` : ""}`;
    const response = await fetch(url, { method, headers, body: body === null ? undefined : body });
    if (!response.ok) {
      throw new Error(await responseError(response));
    }
    return response;
  }

  async function responseError(response) {
    const body = await response.text();
    try {
      const document = new DOMParser().parseFromString(body, "application/xml");
      const code = document.getElementsByTagNameNS("*", "Code")[0]?.textContent;
      const message = document.getElementsByTagNameNS("*", "Message")[0]?.textContent;
      if (code || message) {
        return [code, message].filter(Boolean).join(": ");
      }
    } catch {
      // Fall back to the HTTP status when the server response is not XML.
    }
    return `Request failed (${response.status} ${response.statusText}).`;
  }

  function parseXML(text) {
    const document = new DOMParser().parseFromString(text, "application/xml");
    if (document.getElementsByTagName("parsererror").length > 0) {
      throw new Error("The server returned an invalid XML response.");
    }
    return document;
  }

  function elements(parent, name) {
    return Array.from(parent.getElementsByTagNameNS("*", name));
  }

  function textOf(parent, name) {
    return elements(parent, name)[0]?.textContent || "";
  }

  async function listBuckets(selectBucket = "") {
    const response = await signedRequest("GET", "/");
    const xmlDocument = parseXML(await response.text());
    const buckets = elements(xmlDocument, "Bucket")
      .map((bucket) => textOf(bucket, "Name"))
      .filter(Boolean);
    bucketList.replaceChildren();
    for (const bucket of buckets) {
      const item = document.createElement("li");
      item.className = "bucket-row";
      item.dataset.selected = String(bucket === state.bucket);

      const select = document.createElement("button");
      select.className = "bucket-select";
      select.type = "button";
      select.textContent = bucket;
      select.title = bucket;
      select.addEventListener("click", () => runWithStatus(select, () => selectBucketView(bucket)));
      item.append(select);
      bucketList.append(item);
    }
    document.querySelector("#empty-buckets").hidden = buckets.length > 0;
    if (selectBucket && buckets.includes(selectBucket)) {
      if (state.bucket !== selectBucket) {
        resetBucketView();
      }
      state.bucket = selectBucket;
    } else if (state.bucket && !buckets.includes(state.bucket)) {
      state.bucket = "";
      resetBucketView();
    }
    updateBucketSelection();
    if (state.bucket) {
      updateFolderNavigation();
      await loadVersioning();
      await listObjects();
    } else {
      objectsPanel.hidden = true;
    }
    return buckets;
  }

  function resetBucketView() {
    state.prefix = "";
    state.selectedKeys.clear();
    state.versioning = "";
    state.showVersions = false;
    updateVersioningUI();
  }

  function updateBucketSelection() {
    for (const row of bucketList.children) {
      row.dataset.selected = String(row.querySelector("button").textContent === state.bucket);
    }
    objectsPanel.hidden = !state.bucket;
    document.querySelector("#selected-bucket").textContent = state.bucket;
  }

  async function selectBucketView(bucket) {
    if (state.bucket !== bucket) {
      resetBucketView();
    }
    state.bucket = bucket;
    state.selectedKeys.clear();
    updateBucketSelection();
    updateFolderNavigation();
    await loadVersioning();
    await listObjects();
  }

  function updateVersioningUI() {
    const labels = { Enabled: "Versioning enabled", Suspended: "Versioning suspended" };
    document.querySelector("#versioning-status").textContent = labels[state.versioning] || "Versioning off";
    document.querySelector("#versioning-status").dataset.state = state.versioning || "Off";
    document.querySelector("#enable-versioning").hidden = state.versioning === "Enabled";
    document.querySelector("#suspend-versioning").hidden = state.versioning !== "Enabled";
    document.querySelector("#versions-toggle").hidden = state.versioning === "";
    document.querySelector("#show-versions").checked = state.showVersions;
  }

  async function loadVersioning() {
    const bucket = state.bucket;
    const response = await signedRequest("GET", bucketPath(bucket), [["versioning", ""]]);
    const status = textOf(parseXML(await response.text()), "Status");
    if (state.bucket !== bucket) {
      return;
    }
    state.versioning = status;
    if (!status) {
      state.showVersions = false;
    }
    updateVersioningUI();
  }

  async function setVersioning(status) {
    const bucket = state.bucket;
    const body = `<VersioningConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Status>${status}</Status></VersioningConfiguration>`;
    await signedRequest("PUT", bucketPath(bucket), [["versioning", ""]], body, "application/xml");
    await loadVersioning();
    await listObjects();
    setStatus(
      appStatus,
      status === "Enabled"
        ? "Versioning enabled. Overwrites and deletes now keep earlier versions."
        : "Versioning suspended. Existing versions are kept; new writes replace the null version.",
      "success",
    );
  }

  // Wording appended to delete confirmations and results while versioning is on.
  function versionedDeleteNote() {
    if (state.versioning === "Enabled") {
      return " Versioning is on, so a delete marker is added and earlier versions are kept.";
    }
    if (state.versioning === "Suspended") {
      return " Versioning is suspended: a delete marker replaces the null version, and versions created earlier are kept.";
    }
    return " This cannot be undone.";
  }

  function versionedDeleteStatusNote() {
    return state.versioning ? " Delete markers were added." : "";
  }

  async function listObjects() {
    if (!state.bucket) {
      return;
    }
    if (state.showVersions) {
      await listAllVersions();
    } else {
      await listCurrentObjects();
    }
  }

  async function listCurrentObjects() {
    setStatus(appStatus, `Loading objects in ${state.bucket}...`);
    const objects = [];
    const folders = new Set();
    let token = "";
    const seenTokens = new Set();
    for (let page = 0; page < 10000; page += 1) {
      const query = [
        ["delimiter", "/"],
        ["list-type", "2"],
        ["max-keys", "1000"],
        ["prefix", state.prefix],
      ];
      if (token) {
        query.push(["continuation-token", token]);
      }
      const response = await signedRequest("GET", bucketPath(state.bucket), query);
      const document = parseXML(await response.text());
      for (const content of elements(document, "Contents")) {
        const key = textOf(content, "Key");
        if (key === state.prefix && key.endsWith("/")) {
          continue;
        }
        if (key.endsWith("/") && key.startsWith(state.prefix)) {
          const relative = key.slice(state.prefix.length, -1);
          if (relative && !relative.includes("/")) {
            folders.add(key);
            continue;
          }
        }
        objects.push({
          key,
          size: Number(textOf(content, "Size")),
          modified: textOf(content, "LastModified"),
        });
      }
      for (const commonPrefix of elements(document, "CommonPrefixes")) {
        const prefix = textOf(commonPrefix, "Prefix");
        if (prefix.startsWith(state.prefix) && prefix !== state.prefix) {
          folders.add(prefix);
        }
      }
      const truncated = textOf(document, "IsTruncated") === "true";
      const nextToken = textOf(document, "NextContinuationToken");
      if (!truncated) {
        break;
      }
      if (!nextToken || seenTokens.has(nextToken)) {
        throw new Error("The server returned an invalid object-listing continuation token.");
      }
      seenTokens.add(nextToken);
      token = nextToken;
      if (page === 9999) {
        throw new Error("The listing is too large to display in one view.");
      }
    }
    renderObjects(objects, Array.from(folders));
    const count = objects.length + folders.size;
    setStatus(appStatus, `Loaded ${count} entr${count === 1 ? "y" : "ies"}.`, "success");
  }

  async function listAllVersions() {
    setStatus(appStatus, `Loading versions in ${state.bucket}...`);
    const versions = [];
    const folders = new Set();
    let keyMarker = "";
    let versionMarker = "";
    const seenMarkers = new Set();
    for (let page = 0; page < 10000; page += 1) {
      const query = [
        ["delimiter", "/"],
        ["max-keys", "1000"],
        ["prefix", state.prefix],
        ["versions", ""],
      ];
      if (keyMarker) {
        query.push(["key-marker", keyMarker]);
        if (versionMarker) {
          query.push(["version-id-marker", versionMarker]);
        }
      }
      const response = await signedRequest("GET", bucketPath(state.bucket), query);
      const document = parseXML(await response.text());
      for (const tag of ["Version", "DeleteMarker"]) {
        for (const entry of elements(document, tag)) {
          const key = textOf(entry, "Key");
          if (key === state.prefix && key.endsWith("/")) {
            continue;
          }
          versions.push({
            key,
            versionId: textOf(entry, "VersionId"),
            isLatest: textOf(entry, "IsLatest") === "true",
            deleteMarker: tag === "DeleteMarker",
            size: Number(textOf(entry, "Size")),
            modified: textOf(entry, "LastModified"),
          });
        }
      }
      for (const commonPrefix of elements(document, "CommonPrefixes")) {
        const prefix = textOf(commonPrefix, "Prefix");
        if (prefix.startsWith(state.prefix) && prefix !== state.prefix) {
          folders.add(prefix);
        }
      }
      if (textOf(document, "IsTruncated") !== "true") {
        break;
      }
      keyMarker = textOf(document, "NextKeyMarker");
      versionMarker = textOf(document, "NextVersionIdMarker");
      const marker = `${keyMarker}\u0000${versionMarker}`;
      if (!keyMarker || seenMarkers.has(marker)) {
        throw new Error("The server returned an invalid version-listing marker.");
      }
      seenMarkers.add(marker);
      if (page === 9999) {
        throw new Error("The listing is too large to display in one view.");
      }
    }
    // Versions and delete markers arrive in separate groups; order each key's
    // entries latest first, then newest first.
    versions.sort((a, b) => {
      if (a.key !== b.key) {
        return a.key < b.key ? -1 : 1;
      }
      if (a.isLatest !== b.isLatest) {
        return a.isLatest ? -1 : 1;
      }
      return Date.parse(b.modified) - Date.parse(a.modified) || 0;
    });
    renderVersions(versions, Array.from(folders));
    setStatus(
      appStatus,
      `Loaded ${versions.length} version${versions.length === 1 ? "" : "s"} and ${folders.size} folder${folders.size === 1 ? "" : "s"}.`,
      "success",
    );
  }

  async function listObjectKeys(bucket, prefix) {
    const keys = [];
    let token = "";
    const seenTokens = new Set();
    for (let page = 0; page < 10000; page += 1) {
      const query = [
        ["list-type", "2"],
        ["max-keys", "1000"],
        ["prefix", prefix],
      ];
      if (token) {
        query.push(["continuation-token", token]);
      }
      const response = await signedRequest("GET", bucketPath(bucket), query);
      const document = parseXML(await response.text());
      for (const content of elements(document, "Contents")) {
        keys.push(textOf(content, "Key"));
      }
      const truncated = textOf(document, "IsTruncated") === "true";
      const nextToken = textOf(document, "NextContinuationToken");
      if (!truncated) {
        return keys;
      }
      if (!nextToken || seenTokens.has(nextToken)) {
        throw new Error("The server returned an invalid object-listing continuation token.");
      }
      seenTokens.add(nextToken);
      token = nextToken;
      if (page === 9999) {
        throw new Error("The folder contains too many objects to delete in one operation.");
      }
    }
    return keys;
  }

  function formatSize(size) {
    if (size < 1024) {
      return `${size} B`;
    }
    const units = ["KB", "MB", "GB", "TB"];
    let value = size / 1024;
    let unit = 0;
    while (value >= 1024 && unit < units.length - 1) {
      value /= 1024;
      unit += 1;
    }
    return `${value.toFixed(value >= 10 ? 0 : 1)} ${units[unit]}`;
  }

  function updateFolderNavigation() {
    document.querySelector("#current-prefix").textContent = state.prefix || "Bucket root";
    document.querySelector("#parent-folder").hidden = !state.prefix;
    updateUploadTarget();
  }

  function parentPrefix(prefix) {
    const segments = prefix.replace(/\/$/, "").split("/");
    segments.pop();
    return segments.length ? `${segments.join("/")}/` : "";
  }

  function updateSelectionUI() {
    const checkboxes = Array.from(objectList.querySelectorAll(".object-select"));
    const selectedCount = state.selectedKeys.size;
    for (const checkbox of checkboxes) {
      checkbox.checked = state.selectedKeys.has(checkbox.dataset.key);
    }
    document.querySelector("#download-selected").disabled = selectedCount === 0;
    document.querySelector("#download-selected").textContent = `Download selected (${selectedCount})`;
    document.querySelector("#delete-selected").disabled = selectedCount === 0;
    document.querySelector("#delete-selected").textContent = `Delete selected (${selectedCount})`;
    const selectAll = document.querySelector("#select-all-objects");
    selectAll.disabled = checkboxes.length === 0;
    selectAll.checked = checkboxes.length > 0 && selectedCount === checkboxes.length;
    selectAll.indeterminate = selectedCount > 0 && selectedCount < checkboxes.length;
  }

  function renderObjects(objects, folders) {
    objectList.replaceChildren();
    state.selectedKeys.clear();
    for (const prefix of folders.sort()) {
      const row = document.createElement("tr");
      row.className = "folder-row";
      row.append(document.createElement("td"));
      const nameCell = document.createElement("td");
      const name = prefix.slice(state.prefix.length).replace(/\/$/, "");
      const open = document.createElement("button");
      open.className = "folder-open";
      open.type = "button";
      open.textContent = `${name}/`;
      open.setAttribute("aria-label", `Open folder ${name}`);
      open.addEventListener("click", () => runWithStatus(open, async () => {
        state.prefix = prefix;
        state.selectedKeys.clear();
        updateFolderNavigation();
        await listObjects();
      }));
      nameCell.append(open);
      const sizeCell = document.createElement("td");
      sizeCell.textContent = "Folder";
      const modifiedCell = document.createElement("td");
      modifiedCell.textContent = "-";
      const actionsCell = document.createElement("td");
      const remove = document.createElement("button");
      remove.className = "danger-button delete-button";
      remove.type = "button";
      remove.textContent = "Delete";
      remove.setAttribute("aria-label", `Delete folder ${name} and its contents`);
      remove.addEventListener("click", () => deleteFolder(prefix, remove));
      actionsCell.append(remove);
      row.append(nameCell, sizeCell, modifiedCell, actionsCell);
      objectList.append(row);
    }

    for (const object of objects) {
      const row = document.createElement("tr");
      const selectionCell = document.createElement("td");
      const checkbox = document.createElement("input");
      checkbox.className = "object-select";
      checkbox.type = "checkbox";
      checkbox.dataset.key = object.key;
      checkbox.setAttribute("aria-label", `Select ${object.key}`);
      checkbox.addEventListener("change", () => {
        if (checkbox.checked) {
          state.selectedKeys.add(object.key);
        } else {
          state.selectedKeys.delete(object.key);
        }
        updateSelectionUI();
      });
      selectionCell.append(checkbox);
      const keyCell = document.createElement("td");
      keyCell.className = "object-key";
      keyCell.textContent = object.key.slice(state.prefix.length);
      const sizeCell = document.createElement("td");
      sizeCell.textContent = formatSize(object.size);
      const modifiedCell = document.createElement("td");
      const modified = new Date(object.modified);
      modifiedCell.textContent = Number.isNaN(modified.getTime()) ? object.modified : modified.toLocaleString();
      const actionCell = document.createElement("td");
      const download = document.createElement("button");
      download.className = "quiet-button download-button";
      download.type = "button";
      download.textContent = "Download";
      download.addEventListener("click", () => downloadObject(object.key, download));
      const remove = document.createElement("button");
      remove.className = "danger-button delete-button";
      remove.type = "button";
      remove.textContent = "Delete";
      remove.setAttribute("aria-label", `Delete file ${object.key}`);
      remove.addEventListener("click", () => deleteObject(object.key, remove));
      actionCell.append(download, remove);
      row.append(selectionCell, keyCell, sizeCell, modifiedCell, actionCell);
      objectList.append(row);
    }
    document.querySelector("#object-count").textContent = String(objects.length + folders.length);
    document.querySelector("#empty-objects").hidden = objects.length + folders.length > 0;
    updateSelectionUI();
  }

  function shortVersionId(versionId) {
    return versionId.length > 12 ? `${versionId.slice(0, 8)}…${versionId.slice(-4)}` : versionId;
  }

  // Version view: one row per version or delete marker, with no bulk selection.
  function renderVersions(versions, folders) {
    objectList.replaceChildren();
    state.selectedKeys.clear();
    for (const prefix of folders.sort()) {
      const row = document.createElement("tr");
      row.className = "folder-row";
      row.append(document.createElement("td"));
      const nameCell = document.createElement("td");
      const name = prefix.slice(state.prefix.length).replace(/\/$/, "");
      const open = document.createElement("button");
      open.className = "folder-open";
      open.type = "button";
      open.textContent = `${name}/`;
      open.setAttribute("aria-label", `Open folder ${name}`);
      open.addEventListener("click", () => runWithStatus(open, async () => {
        state.prefix = prefix;
        state.selectedKeys.clear();
        updateFolderNavigation();
        await listObjects();
      }));
      nameCell.append(open);
      const sizeCell = document.createElement("td");
      sizeCell.textContent = "Folder";
      const modifiedCell = document.createElement("td");
      modifiedCell.textContent = "-";
      row.append(nameCell, sizeCell, modifiedCell, document.createElement("td"));
      objectList.append(row);
    }

    for (const version of versions) {
      const row = document.createElement("tr");
      row.className = "version-row";
      row.dataset.latest = String(version.isLatest);
      row.dataset.marker = String(version.deleteMarker);
      row.append(document.createElement("td"));

      const keyCell = document.createElement("td");
      keyCell.className = "object-key";
      const keyName = document.createElement("span");
      keyName.textContent = version.key.slice(state.prefix.length);
      const meta = document.createElement("span");
      meta.className = "version-meta";
      const id = document.createElement("code");
      id.className = "version-id";
      id.textContent = shortVersionId(version.versionId);
      id.title = version.versionId;
      meta.append(id);
      if (version.isLatest) {
        const badge = document.createElement("span");
        badge.className = "badge badge-latest";
        badge.textContent = "Latest";
        meta.append(badge);
      }
      if (version.deleteMarker) {
        const badge = document.createElement("span");
        badge.className = "badge badge-marker";
        badge.textContent = "Delete marker";
        meta.append(badge);
      }
      keyCell.append(keyName, meta);

      const sizeCell = document.createElement("td");
      sizeCell.textContent = version.deleteMarker ? "-" : formatSize(version.size);
      const modifiedCell = document.createElement("td");
      const modified = new Date(version.modified);
      modifiedCell.textContent = Number.isNaN(modified.getTime()) ? version.modified : modified.toLocaleString();

      const actionCell = document.createElement("td");
      if (!version.deleteMarker) {
        const download = document.createElement("button");
        download.className = "quiet-button download-button";
        download.type = "button";
        download.textContent = "Download";
        download.setAttribute("aria-label", `Download version ${version.versionId} of ${version.key}`);
        download.addEventListener("click", () => downloadObject(version.key, download, version.versionId));
        actionCell.append(download);
      }
      const remove = document.createElement("button");
      remove.className = "danger-button delete-button";
      remove.type = "button";
      remove.textContent = version.deleteMarker ? "Remove marker" : "Delete version";
      remove.setAttribute(
        "aria-label",
        `${version.deleteMarker ? "Remove delete marker" : "Permanently delete version"} ${version.versionId} of ${version.key}`,
      );
      remove.addEventListener("click", () => deleteVersion(version, remove));
      actionCell.append(remove);

      row.append(keyCell, sizeCell, modifiedCell, actionCell);
      objectList.append(row);
    }
    document.querySelector("#object-count").textContent = String(versions.length + folders.length);
    document.querySelector("#empty-objects").hidden = versions.length + folders.length > 0;
    updateSelectionUI();
  }

  async function startObjectDownload(bucket, key, versionId = "") {
    const response = await signedRequest("GET", objectPath(bucket, key), versionId ? [["versionId", versionId]] : []);
    const blob = await response.blob();
    const url = URL.createObjectURL(blob);
    const link = document.createElement("a");
    link.href = url;
    link.download = key.split("/").pop() || key;
    document.body.append(link);
    link.click();
    link.remove();
    setTimeout(() => URL.revokeObjectURL(url), 1000);
  }

  async function downloadObject(key, button, versionId = "") {
    button.disabled = true;
    const label = versionId ? `${key} (version ${shortVersionId(versionId)})` : key;
    setStatus(appStatus, `Downloading ${label}...`);
    try {
      await startObjectDownload(state.bucket, key, versionId);
      setStatus(appStatus, `Downloaded ${label}.`, "success");
    } catch (error) {
      setStatus(appStatus, error.message, "error");
    } finally {
      button.disabled = false;
    }
  }

  async function downloadSelectedObjects(button) {
    const bucket = state.bucket;
    const prefix = state.prefix;
    const keys = Array.from(state.selectedKeys);
    if (keys.length === 0) {
      return;
    }
    let completed = 0;
    await runWithStatus(button, async () => {
      for (const key of keys) {
        setStatus(appStatus, `Downloading ${completed + 1} of ${keys.length}: ${key}...`);
        try {
          await startObjectDownload(bucket, key);
        } catch (error) {
          throw new Error(`Downloaded ${completed} of ${keys.length}; failed on ${key}: ${error.message}`);
        }
        completed += 1;
      }
      if (state.bucket === bucket && state.prefix === prefix) {
        state.selectedKeys.clear();
      }
      updateSelectionUI();
      setStatus(appStatus, `Downloaded ${completed} files.`, "success");
    });
  }

  async function deleteObjectKeys(bucket, keys) {
    let deleted = 0;
    for (const key of keys) {
      setStatus(appStatus, `Deleting ${deleted + 1} of ${keys.length}: ${key}...`);
      try {
        await signedRequest("DELETE", objectPath(bucket, key));
      } catch (error) {
        throw new Error(`Deleted ${deleted} of ${keys.length} objects before failing on ${key}: ${error.message}`);
      }
      deleted += 1;
    }
    return deleted;
  }

  async function deleteKeysAndRefresh(bucket, prefix, keys) {
    let deleted;
    try {
      deleted = await deleteObjectKeys(bucket, keys);
    } catch (error) {
      if (state.bucket === bucket && state.prefix === prefix) {
        try {
          await listObjects();
        } catch (refreshError) {
          throw new Error(`${error.message}; refreshing the list also failed: ${refreshError.message}`);
        }
      }
      throw error;
    }
    if (state.bucket === bucket && state.prefix === prefix) {
      try {
        await listObjects();
      } catch (error) {
        throw new Error(`Deleted ${deleted} objects, but refreshing the list failed: ${error.message}`);
      }
    }
    return deleted;
  }

  async function deleteObject(key, button) {
    const bucket = state.bucket;
    const prefix = state.prefix;
    if (!confirm(`Delete file "${key}"?${versionedDeleteNote()}`)) {
      return;
    }
    await runWithStatus(button, async () => {
      await deleteKeysAndRefresh(bucket, prefix, [key]);
      setStatus(appStatus, `Deleted ${key}.${versionedDeleteStatusNote()}`, "success");
    });
  }

  async function deleteVersion(version, button) {
    const bucket = state.bucket;
    const prefix = state.prefix;
    const message = version.deleteMarker
      ? `Remove the delete marker for "${version.key}"? The previous version becomes visible again.`
      : `Permanently delete version ${version.versionId} of "${version.key}"? This cannot be undone.`;
    if (!confirm(message)) {
      return;
    }
    await runWithStatus(button, async () => {
      await signedRequest("DELETE", objectPath(bucket, version.key), [["versionId", version.versionId]]);
      if (state.bucket === bucket && state.prefix === prefix) {
        await listObjects();
      }
      setStatus(
        appStatus,
        version.deleteMarker ? `Removed the delete marker for ${version.key}.` : `Permanently deleted a version of ${version.key}.`,
        "success",
      );
    });
  }

  async function deleteFolder(prefix, button) {
    const bucket = state.bucket;
    const currentPrefix = state.prefix;
    if (!confirm(`Delete folder "${prefix}" and all objects beneath it recursively?${versionedDeleteNote()}`)) {
      return;
    }
    await runWithStatus(button, async () => {
      const keys = await listObjectKeys(bucket, prefix);
      const deleted = await deleteKeysAndRefresh(bucket, currentPrefix, keys);
      const name = prefix.slice(currentPrefix.length);
      setStatus(
        appStatus,
        `Deleted folder ${name} and ${deleted} object${deleted === 1 ? "" : "s"}.${versionedDeleteStatusNote()}`,
        "success",
      );
    });
  }

  async function deleteSelectedObjects(button) {
    const bucket = state.bucket;
    const prefix = state.prefix;
    const keys = Array.from(state.selectedKeys);
    if (
      keys.length === 0 ||
      !confirm(`Delete ${keys.length} selected file${keys.length === 1 ? "" : "s"}?${versionedDeleteNote()}`)
    ) {
      return;
    }
    await runWithStatus(button, async () => {
      const deleted = await deleteKeysAndRefresh(bucket, prefix, keys);
      if (state.bucket === bucket && state.prefix === prefix) {
        state.selectedKeys.clear();
      }
      updateSelectionUI();
      setStatus(appStatus, `Deleted ${deleted} file${deleted === 1 ? "" : "s"}.${versionedDeleteStatusNote()}`, "success");
    });
  }

  async function runWithStatus(button, action) {
    button.disabled = true;
    setStatus(appStatus, "Working...");
    try {
      await action();
    } catch (error) {
      setStatus(appStatus, error.message, "error");
    } finally {
      button.disabled = false;
    }
  }

  loginForm.addEventListener("submit", async (event) => {
    event.preventDefault();
    const accessKey = document.querySelector("#access-key").value.trim();
    const secretInput = document.querySelector("#secret-key");
    const secretKey = secretInput.value;
    const region = document.querySelector("#region").value.trim();
    secretInput.value = "";
    if (!window.isSecureContext || !crypto.subtle) {
      setStatus(loginStatus, "Secure browser cryptography is unavailable. Use localhost or HTTPS.", "error");
      return;
    }
    state.accessKey = accessKey;
    state.secretKey = secretKey;
    state.region = region;
    try {
      await listBuckets();
      loginPanel.hidden = true;
      consolePanel.hidden = false;
      setStatus(appStatus, "Connected to Tinio.", "success");
    } catch (error) {
      state.accessKey = "";
      state.secretKey = "";
      state.region = "";
      setStatus(loginStatus, error.message, "error");
    }
  });

  document.querySelector("#create-bucket-form").addEventListener("submit", async (event) => {
    event.preventDefault();
    const form = event.currentTarget;
    if (!form.reportValidity()) {
      return;
    }
    const bucket = document.querySelector("#new-bucket-name").value.trim();
    await runWithStatus(form.querySelector("button"), async () => {
      await signedRequest("PUT", bucketPath(bucket));
      document.querySelector("#new-bucket-name").value = "";
      await listBuckets(bucket);
      setStatus(appStatus, `Created bucket ${bucket}.`, "success");
    });
  });

  document.querySelector("#refresh-buckets").addEventListener("click", (event) => {
    runWithStatus(event.currentTarget, () => listBuckets());
  });

  document.querySelector("#refresh-objects").addEventListener("click", (event) => {
    runWithStatus(event.currentTarget, () => listObjects());
  });

  document.querySelector("#enable-versioning").addEventListener("click", (event) => {
    runWithStatus(event.currentTarget, () => setVersioning("Enabled"));
  });

  document.querySelector("#suspend-versioning").addEventListener("click", (event) => {
    if (!confirm("Suspend versioning? Existing versions are kept, but new writes and deletes will replace the null version.")) {
      return;
    }
    runWithStatus(event.currentTarget, () => setVersioning("Suspended"));
  });

  document.querySelector("#show-versions").addEventListener("change", (event) => {
    const checkbox = event.currentTarget;
    state.showVersions = checkbox.checked;
    state.selectedKeys.clear();
    runWithStatus(checkbox, async () => {
      try {
        await listObjects();
      } catch (error) {
        state.showVersions = !checkbox.checked;
        checkbox.checked = state.showVersions;
        throw error;
      }
    });
  });

  document.querySelector("#delete-bucket").addEventListener("click", (event) => {
    if (
      !state.bucket ||
      !confirm(`Delete bucket "${state.bucket}"? The bucket must be empty, including old versions and delete markers.`)
    ) {
      return;
    }
    const bucket = state.bucket;
    runWithStatus(event.currentTarget, async () => {
      await signedRequest("DELETE", bucketPath(bucket));
      state.bucket = "";
      resetBucketView();
      await listBuckets();
      setStatus(appStatus, `Deleted bucket ${bucket}.`, "success");
    });
  });

  const fileInput = document.querySelector("#file-input");
  const objectKeyInput = document.querySelector("#object-key");
  const objectKeyLabel = document.querySelector("#object-key-label");

  function updateUploadTarget() {
    const files = Array.from(fileInput.files || []);
    const isAutofilled = objectKeyInput.dataset.autofilled !== "false";
    if (files.length === 1) {
      objectKeyLabel.textContent = "Object key";
      if (isAutofilled) {
        objectKeyInput.value = `${state.prefix}${files[0].name}`;
        objectKeyInput.dataset.autofilled = "true";
      }
      return;
    }
    if (files.length > 1) {
      objectKeyLabel.textContent = "Destination prefix";
      if (isAutofilled) {
        objectKeyInput.value = state.prefix;
        objectKeyInput.dataset.autofilled = "true";
      }
      return;
    }
    objectKeyLabel.textContent = "Object key";
    if (isAutofilled) {
      objectKeyInput.value = "";
    }
  }

  fileInput.addEventListener("change", () => {
    updateUploadTarget();
  });
  objectKeyInput.addEventListener("input", () => {
    objectKeyInput.dataset.autofilled = "false";
    objectKeyLabel.textContent = fileInput.files.length > 1 ? "Destination prefix" : "Object key";
  });

  document.querySelector("#create-folder-form").addEventListener("submit", async (event) => {
    event.preventDefault();
    const form = event.currentTarget;
    if (!form.reportValidity()) {
      return;
    }
    const name = document.querySelector("#new-folder-name").value.trim();
    if (!name || name === "." || name === ".." || name.includes("/") || name.includes("\\")) {
      setStatus(appStatus, "Enter a folder name without path separators.", "error");
      return;
    }
    const key = `${state.prefix}${name}/`;
    if (encoder.encode(key).length > 1024 || key.includes("\0")) {
      setStatus(appStatus, "The folder key exceeds the 1024-byte S3 limit.", "error");
      return;
    }
    await runWithStatus(form.querySelector("button"), async () => {
      await signedRequest("PUT", objectPath(state.bucket, key), [], null, "application/x-directory");
      document.querySelector("#new-folder-name").value = "";
      await listObjects();
      setStatus(appStatus, `Created folder ${name}/.`, "success");
    });
  });

  document.querySelector("#parent-folder").addEventListener("click", (event) => {
    runWithStatus(event.currentTarget, async () => {
      state.prefix = parentPrefix(state.prefix);
      state.selectedKeys.clear();
      updateFolderNavigation();
      await listObjects();
    });
  });

  document.querySelector("#select-all-objects").addEventListener("change", (event) => {
    const checkboxes = Array.from(objectList.querySelectorAll(".object-select"));
    if (event.currentTarget.checked) {
      for (const checkbox of checkboxes) {
        state.selectedKeys.add(checkbox.dataset.key);
        checkbox.checked = true;
      }
    } else {
      state.selectedKeys.clear();
      for (const checkbox of checkboxes) {
        checkbox.checked = false;
      }
    }
    updateSelectionUI();
  });

  document.querySelector("#download-selected").addEventListener("click", async (event) => {
    await downloadSelectedObjects(event.currentTarget);
    updateSelectionUI();
  });

  document.querySelector("#delete-selected").addEventListener("click", async (event) => {
    await deleteSelectedObjects(event.currentTarget);
    updateSelectionUI();
  });

  document.querySelector("#upload-form").addEventListener("submit", async (event) => {
    event.preventDefault();
    const form = event.currentTarget;
    if (!form.reportValidity()) {
      return;
    }
    const files = Array.from(fileInput.files || []);
    if (files.length === 0) {
      setStatus(appStatus, "Choose at least one file.", "error");
      return;
    }
    const target = objectKeyInput.value.trim();
    let prefix = "";
    let keys;
    if (files.length === 1) {
      let key = target || `${state.prefix}${files[0].name}`;
      if (key.endsWith("/")) {
        key += files[0].name;
      }
      keys = [key];
    } else {
      prefix = target || state.prefix;
      if (prefix && !prefix.endsWith("/")) {
        prefix += "/";
      }
      keys = files.map((file) => `${prefix}${file.webkitRelativePath || file.name}`);
    }
    if (
      keys.some((key) => !key || encoder.encode(key).length > 1024 || key.includes("\0")) ||
      new Set(keys).size !== keys.length
    ) {
      setStatus(appStatus, "The upload contains an invalid or duplicate object key.", "error");
      return;
    }
    const bucket = state.bucket;
    let uploaded = 0;
    await runWithStatus(form.querySelector("button"), async () => {
      try {
        for (let index = 0; index < files.length; index += 1) {
          setStatus(appStatus, `Uploading ${index + 1} of ${files.length}: ${keys[index]}...`);
          const file = files[index];
          await signedRequest(
            "PUT",
            objectPath(bucket, keys[index]),
            [],
            file,
            file.type || "application/octet-stream",
          );
          uploaded += 1;
        }
      } catch (error) {
        if (uploaded > 0) {
          throw new Error(`Uploaded ${uploaded} of ${files.length} files before the error: ${error.message}`);
        }
        throw error;
      }
      await listObjects();
      fileInput.value = "";
      objectKeyInput.value = "";
      objectKeyInput.dataset.autofilled = "true";
      updateUploadTarget();
      setStatus(appStatus, `Uploaded ${uploaded} file${uploaded === 1 ? "" : "s"}.`, "success");
    });
  });

  document.querySelector("#logout-button").addEventListener("click", () => {
    state.accessKey = "";
    state.secretKey = "";
    state.region = "";
    state.bucket = "";
    resetBucketView();
    bucketList.replaceChildren();
    objectList.replaceChildren();
    loginPanel.hidden = false;
    consolePanel.hidden = true;
    document.querySelector("#access-key").value = "";
    setStatus(loginStatus, "Signed out.");
  });
})();
