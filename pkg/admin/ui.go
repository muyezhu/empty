package admin

const dashboardHTML = `<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="UTF-8" />
  <meta name="viewport" content="width=device-width, initial-scale=1.0" />
  <title>GCP Agent Fleet Governance Control Plane</title>
  <style>
    :root {
      --bg: #f8fafc;
      --surface: #ffffff;
      --border: #e2e8f0;
      --text: #0f172a;
      --muted: #475569;
      --primary: #1a73e8;
      --primary-hover: #1557b0;
      --success: #137333;
      --success-bg: #e6f4ea;
      --danger: #c5221f;
      --danger-bg: #fce8e6;
      --warn: #b06000;
      --warn-bg: #fef7e0;
    }
    * { box-sizing: border-box; margin: 0; padding: 0; }
    body {
      font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, "Helvetica Neue", Arial, sans-serif;
      background: var(--bg);
      color: var(--text);
      line-height: 1.5;
    }
    header {
      background: #0f172a;
      color: #ffffff;
      padding: 16px 32px;
      display: flex;
      justify-content: space-between;
      align-items: center;
      border-bottom: 3px solid var(--primary);
    }
    header h1 { font-size: 18px; font-weight: 600; letter-spacing: 0.2px; }
    .region-badge {
      background: rgba(26, 115, 232, 0.25);
      border: 1px solid #60a5fa;
      color: #dbeafe;
      padding: 4px 12px;
      border-radius: 999px;
      font-size: 12px;
      font-weight: 600;
    }
    main { max-width: 1280px; margin: 24px auto; padding: 0 24px 48px; }
    .metrics-grid {
      display: grid;
      grid-template-columns: repeat(4, 1fr);
      gap: 16px;
      margin-bottom: 24px;
    }
    .card {
      background: var(--surface);
      border: 1px solid var(--border);
      border-radius: 10px;
      padding: 18px 20px;
      box-shadow: 0 1px 2px rgba(15, 23, 42, 0.04);
    }
    .metric-label { font-size: 12px; font-weight: 600; text-transform: uppercase; color: var(--muted); letter-spacing: 0.5px; }
    .metric-value { font-size: 28px; font-weight: 700; margin-top: 6px; color: var(--text); }
    .metric-sub { font-size: 12px; color: var(--muted); margin-top: 4px; }
    .layout-grid {
      display: grid;
      grid-template-columns: 1.35fr 1fr;
      gap: 20px;
      margin-bottom: 20px;
    }
    h2 { font-size: 16px; font-weight: 600; margin-bottom: 14px; display: flex; justify-content: space-between; align-items: center; }
    table { width: 100%; border-collapse: collapse; font-size: 13px; }
    th, td { text-align: left; padding: 10px 8px; border-bottom: 1px solid var(--border); }
    th { font-size: 11px; text-transform: uppercase; color: var(--muted); letter-spacing: 0.4px; }
    .pill {
      display: inline-block;
      padding: 2px 8px;
      border-radius: 999px;
      font-size: 11px;
      font-weight: 600;
    }
    .pill-allow { background: var(--success-bg); color: var(--success); }
    .pill-deny { background: var(--danger-bg); color: var(--danger); }
    .pill-warn { background: var(--warn-bg); color: var(--warn); }
    form { display: grid; grid-template-columns: 1fr 1fr; gap: 10px; margin-bottom: 14px; }
    input {
      padding: 8px 10px;
      border: 1px solid var(--border);
      border-radius: 6px;
      font-size: 13px;
      width: 100%;
    }
    button {
      background: var(--primary);
      color: #fff;
      border: none;
      border-radius: 6px;
      padding: 8px 14px;
      font-size: 13px;
      font-weight: 600;
      cursor: pointer;
    }
    button:hover { background: var(--primary-hover); }
    button.btn-sm { padding: 4px 10px; font-size: 11px; }
    button.btn-danger { background: var(--danger); }
    .feedback { font-size: 12px; margin-bottom: 10px; min-height: 18px; color: var(--success); font-weight: 500; }
    .mono { font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace; font-size: 12px; }
  </style>
</head>
<body>
  <header>
    <div>
      <h1>Google Cloud Agent Fleet Governance — Control Plane</h1>
    </div>
    <div id="regionBadge" class="region-badge">Region: loading...</div>
  </header>

  <main>
    <section class="metrics-grid">
      <div class="card">
        <div class="metric-label">Compliance Coverage</div>
        <div id="mCoverage" class="metric-value">100.0%</div>
        <div id="mTotalReq" class="metric-sub">0 intercepted requests</div>
      </div>
      <div class="card">
        <div class="metric-label">Interception Latency (p99)</div>
        <div id="mP99" class="metric-value">0 &micro;s</div>
        <div id="mP50" class="metric-sub">p50: 0 &micro;s &middot; Budget: &lt; 5,000 &micro;s</div>
      </div>
      <div class="card">
        <div class="metric-label">Resilience &amp; Fallbacks</div>
        <div id="mFallbacks" class="metric-value">0</div>
        <div id="mRetries" class="metric-sub">0 retries &middot; 0 rate-limited</div>
      </div>
      <div class="card">
        <div class="metric-label">Unhandled Operational Errors</div>
        <div id="mUnhandled" class="metric-value" style="color: var(--success);">0</div>
        <div id="mAuditCount" class="metric-sub">0 audit events emitted</div>
      </div>
    </section>

    <section class="layout-grid">
      <div class="card">
        <h2>
          <span>Global Governance Policies</span>
          <span class="pill pill-allow">Immediate Enforcement</span>
        </h2>
        <form id="policyForm">
          <input id="pId" placeholder="Policy ID (e.g. pol-prod-guard)" required />
          <input id="pName" placeholder="Policy Name" required />
          <input id="pTenant" placeholder="Tenant ID (* for global)" value="*" required />
          <input id="pBlockedTools" placeholder="Blocked tools (comma-separated)" />
          <input id="pAllowedModels" placeholder="Allowed models (comma-separated)" />
          <button type="submit">Enforce Policy</button>
        </form>
        <div id="policyFeedback" class="feedback"></div>
        <table>
          <thead>
            <tr>
              <th>ID</th>
              <th>Name</th>
              <th>Tenant</th>
              <th>Guardrails</th>
              <th>Status</th>
              <th>Action</th>
            </tr>
          </thead>
          <tbody id="policiesBody"></tbody>
        </table>
      </div>

      <div class="card">
        <h2>
          <span>Governed Agent Fleet</span>
          <span id="agentCount" class="pill pill-allow">0 Active</span>
        </h2>
        <table>
          <thead>
            <tr>
              <th>Agent ID</th>
              <th>Tenant</th>
              <th>Model</th>
              <th>Region</th>
              <th>Status</th>
            </tr>
          </thead>
          <tbody id="agentsBody"></tbody>
        </table>
      </div>
    </section>

    <section class="card">
      <h2>
        <span>Real-Time Audit &amp; Policy Decision Stream</span>
        <span id="auditRegionLabel" class="pill pill-allow">Residency Enforced</span>
      </h2>
      <table>
        <thead>
          <tr>
            <th>Event ID</th>
            <th>Type</th>
            <th>Tenant</th>
            <th>Action</th>
            <th>Outcome</th>
            <th>Audit Region</th>
            <th>Reason</th>
          </tr>
        </thead>
        <tbody id="auditBody"></tbody>
      </table>
    </section>
  </main>

  <script>
    async function refresh() {
      const [telRes, polRes, agRes, audRes] = await Promise.all([
        fetch('/api/v1/telemetry').then(r => r.json()),
        fetch('/api/v1/policies').then(r => r.json()),
        fetch('/api/v1/agents').then(r => r.json()),
        fetch('/api/v1/audit?limit=15').then(r => r.json()),
      ]);

      document.getElementById('regionBadge').textContent =
        'Region: ' + telRes.region + ' | Audit Residency: ' + telRes.audit_region;
      document.getElementById('auditRegionLabel').textContent =
        'Audit Sink: ' + telRes.audit_region;

      document.getElementById('mCoverage').textContent = telRes.compliance_coverage_pct.toFixed(1) + '%';
      document.getElementById('mTotalReq').textContent =
        telRes.total_requests + ' total (' + telRes.allowed_requests + ' allow, ' + telRes.denied_requests + ' deny)';
      document.getElementById('mP99').innerHTML = telRes.interception_p99_micros + ' &micro;s';
      document.getElementById('mP50').innerHTML =
        'p50: ' + telRes.interception_p50_micros + ' &micro;s &middot; Budget: &lt; 5,000 &micro;s';
      document.getElementById('mFallbacks').textContent = telRes.fallback_requests;
      document.getElementById('mRetries').textContent =
        telRes.retry_attempts + ' retries · ' + telRes.rate_limited_requests + ' rate-limited';
      document.getElementById('mUnhandled').textContent = telRes.unhandled_errors;
      document.getElementById('mAuditCount').textContent = telRes.audit_events_emitted + ' audit events emitted';

      const policies = polRes.policies || [];
      document.getElementById('policiesBody').innerHTML = policies.map(p => {
        const rules = [];
        if (p.blocked_tools && p.blocked_tools.length) rules.push('block: ' + p.blocked_tools.join(', '));
        if (p.allowed_models && p.allowed_models.length) rules.push('models: ' + p.allowed_models.join(', '));
        if (p.max_payload_bytes) rules.push('max: ' + p.max_payload_bytes + 'B');
        return '<tr>' +
          '<td class="mono">' + p.id + '</td>' +
          '<td>' + p.name + '</td>' +
          '<td class="mono">' + p.tenant_id + '</td>' +
          '<td>' + (rules.join(' | ') || 'baseline') + '</td>' +
          '<td><span class="pill ' + (p.enabled ? 'pill-allow' : 'pill-warn') + '">' + (p.enabled ? 'ENFORCED' : 'DISABLED') + '</span></td>' +
          '<td><button class="btn-sm btn-danger" onclick="deletePolicy(\'' + p.id + '\')">Remove</button></td>' +
          '</tr>';
      }).join('');

      const agents = agRes.agents || [];
      document.getElementById('agentCount').textContent = agents.length + ' Active';
      document.getElementById('agentsBody').innerHTML = agents.map(a =>
        '<tr>' +
        '<td class="mono">' + a.id + '</td>' +
        '<td class="mono">' + a.tenant_id + '</td>' +
        '<td>' + (a.model || '-') + '</td>' +
        '<td class="mono">' + a.region + '</td>' +
        '<td><span class="pill pill-allow">' + a.status + '</span></td>' +
        '</tr>'
      ).join('');

      const events = audRes.events || [];
      document.getElementById('auditBody').innerHTML = events.map(e => {
        const cls = (e.outcome === 'DENY' || e.outcome === 'RATE_LIMITED') ? 'pill-deny'
          : (e.outcome === 'FALLBACK' || e.outcome === 'RETRYING' || e.outcome === 'OPEN') ? 'pill-warn'
          : 'pill-allow';
        return '<tr>' +
          '<td class="mono">' + e.id + '</td>' +
          '<td class="mono">' + e.type + '</td>' +
          '<td class="mono">' + e.tenant_id + '</td>' +
          '<td class="mono">' + e.action + '</td>' +
          '<td><span class="pill ' + cls + '">' + e.outcome + '</span></td>' +
          '<td class="mono">' + e.audit_region + '</td>' +
          '<td>' + (e.reason || '-') + '</td>' +
          '</tr>';
      }).join('');
    }

    async function deletePolicy(id) {
      await fetch('/api/v1/policies/' + encodeURIComponent(id), { method: 'DELETE' });
      document.getElementById('policyFeedback').textContent = 'Removed policy ' + id + ' globally.';
      refresh();
    }

    document.getElementById('policyForm').addEventListener('submit', async (ev) => {
      ev.preventDefault();
      const splitCSV = v => v.split(',').map(s => s.trim()).filter(Boolean);
      const body = {
        id: document.getElementById('pId').value.trim(),
        name: document.getElementById('pName').value.trim(),
        tenant_id: document.getElementById('pTenant').value.trim(),
        enabled: true,
        priority: 100,
        blocked_tools: splitCSV(document.getElementById('pBlockedTools').value),
        allowed_models: splitCSV(document.getElementById('pAllowedModels').value),
      };
      const res = await fetch('/api/v1/policies', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body),
      });
      const fb = document.getElementById('policyFeedback');
      if (res.ok) {
        fb.style.color = 'var(--success)';
        fb.textContent = 'Policy ' + body.id + ' enforced globally.';
        ev.target.reset();
        document.getElementById('pTenant').value = '*';
        refresh();
      } else {
        const err = await res.json();
        fb.style.color = 'var(--danger)';
        fb.textContent = 'Error: ' + (err.error || res.statusText);
      }
    });

    refresh();
    setInterval(refresh, 3000);
  </script>
</body>
</html>
`
