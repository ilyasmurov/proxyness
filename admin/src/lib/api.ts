import { authHeaders, clearCredentials } from "./auth";

const API_URL = import.meta.env.VITE_API_URL || "https://proxyness.smurov.com";
const BASE = `${API_URL}/admin/api`;

async function request(path: string, options?: RequestInit) {
  const res = await fetch(BASE + path, {
    ...options,
    headers: {
      "Content-Type": "application/json",
      ...authHeaders(),
      ...options?.headers,
    },
  });
  if (res.status === 401) {
    clearCredentials();
    window.location.reload();
    throw new Error("Unauthorized");
  }
  if (!res.ok) throw new Error(await res.text());
  if (res.status === 204) return null;
  return res.json();
}

export interface User {
  id: number;
  name: string;
  created_at: string;
  device_count: number;
}

export interface Device {
  id: number;
  user_id: number;
  name: string;
  key: string;
  active: boolean;
  created_at: string;
}

export interface ActiveConn {
  device_id: number;
  device_name: string;
  user_name: string;
  started_at: string;
  bytes_in: number;
  bytes_out: number;
}

export interface TrafficStat {
  device_id: number;
  device_name: string;
  user_name: string;
  bytes_in: number;
  bytes_out: number;
  connections: number;
}

export interface Overview {
  total_bytes_in: number;
  total_bytes_out: number;
  active_connections: number;
  total_devices: number;
}

export interface DailyTraffic {
  day: string;
  bytes_in: number;
  bytes_out: number;
  connections: number;
}

export interface DeviceRate {
  device_id: number;
  device_name: string;
  user_name: string;
  version: string;
  download: number;
  upload: number;
  total_bytes: number;
  connections: number;
  tls_conns: number;
  raw_conns: number;
  history: Array<{ t: number; down: number; up: number }>;
}

export interface BandwidthPoint {
  t: number;
  rx: number;
  tx: number;
  rx_mbps: number;
  tx_mbps: number;
}

export interface BandwidthInterface {
  name: string;
  total_rx: number;
  total_tx: number;
  fiveminute: BandwidthPoint[];
  hour: BandwidthPoint[];
  day: BandwidthPoint[];
}

export interface BandwidthSnapshot {
  updated_at: number;
  stale: boolean;
  interfaces: BandwidthInterface[];
}

export interface ChangelogEntry {
  id: string;
  title: string;
  description: string;
  type: "feature" | "fix" | "improvement";
  createdAt: string;
}

export interface ChangelogResponse {
  entries: ChangelogEntry[];
  total: number;
  page: number;
  pages: number;
}

export interface LogEntry {
  id: number;
  level: string;
  message: string;
  created_at: string;
}

export interface LogsResponse {
  entries: LogEntry[];
  total: number;
}

export interface SiteWithStats {
  id: number;
  slug: string;
  label: string;
  primary_domain: string;
  approved: boolean;
  created_by_user_id: number | null;
  created_by_user_name: string;
  users_count: number;
  domains_count: number;
  created_at: string;
}

export interface SiteDomainRow {
  domain: string;
  is_primary: boolean;
}

export interface SiteUserRow {
  id: number;
  name: string;
  enabled: boolean;
  updated_at: number;
}

export interface SiteDetail {
  id: number;
  slug: string;
  label: string;
  primary_domain: string;
  approved: boolean;
  created_by_user_id: number | null;
  created_by_user_name: string;
  created_at: string;
  domains: SiteDomainRow[];
  users: SiteUserRow[];
}

const CONFIG_BASE = `${API_URL}/api/admin`;

async function configRequest(path: string, options?: RequestInit) {
  const res = await fetch(CONFIG_BASE + path, {
    ...options,
    headers: {
      "Content-Type": "application/json",
      ...authHeaders(),
      ...options?.headers,
    },
  });
  if (res.status === 401) {
    clearCredentials();
    window.location.reload();
    throw new Error("Unauthorized");
  }
  if (!res.ok) throw new Error(await res.text());
  if (res.status === 204) return null;
  return res.json();
}

export interface Notification {
  id: string;
  type: string;
  title: string;
  message?: string;
  action?: any;
  active: boolean;
  beta_only: boolean;
  created_at: string;
  expires_at?: string;
  delivery_count?: number;
}

export interface NotificationDelivery {
  device_key: string;
  delivered_at: string;
}

// PRXNS-23: live traffic map from GET /admin/api/topology
export type TopologyState = "ok" | "down" | "unknown";
export interface TopologyCheck {
  id: string; label: string; state: TopologyState; latency_ms: number; devices: number;
  checked_at: string; detail?: string; error?: string;
}
export interface TopologyNode {
  id: string; kind: "clients" | "bridge" | "exit" | "route" | "internet" | "control" | "source" | "egress";
  // route nodes (PRXNS-35): monitoring-only paths from service_config.routes
  route_kind?: "tls" | "awg"; feeds?: string[];
  reached_via?: string; // exit nodes: bridge/hop that answered when the direct probe did not
  label: string; sub?: string; addr?: string; via?: string; state: TopologyState;
  latency_ms?: number; devices: number; total_devices?: number; error?: string; checks?: TopologyCheck[];
}
export interface TopologyEdge {
  id: string; from: string; to: string; state: TopologyState; label: string;
  latency_ms?: number; devices: number; error?: string;
}
export interface TopologySnapshot {
  checked_at: string; interval_s: number; overall: TopologyState;
  nodes: TopologyNode[]; edges: TopologyEdge[]; checks: TopologyCheck[];
}

export interface ServiceConfigMap {
  [key: string]: string;
}

export const api = {
  listUsers: (): Promise<User[]> => request("/users"),
  createUser: (name: string): Promise<User> =>
    request("/users", { method: "POST", body: JSON.stringify({ name }) }),
  deleteUser: (id: number) =>
    request(`/users/${id}`, { method: "DELETE" }),
  listDevices: (userId: number): Promise<Device[]> =>
    request(`/users/${userId}/devices`),
  createDevice: (userId: number, name: string): Promise<Device> =>
    request(`/users/${userId}/devices`, { method: "POST", body: JSON.stringify({ name }) }),
  toggleDevice: (id: number, active: boolean) =>
    request(`/devices/${id}`, { method: "PATCH", body: JSON.stringify({ active }) }),
  deleteDevice: (id: number) =>
    request(`/devices/${id}`, { method: "DELETE" }),
  overview: (): Promise<Overview> => request("/stats/overview"),
  activeConns: (): Promise<ActiveConn[]> => request("/stats/active"),
  traffic: (period: string): Promise<TrafficStat[]> =>
    request(`/stats/traffic?period=${period}`),
  trafficDaily: (deviceId: number): Promise<DailyTraffic[]> =>
    request(`/stats/traffic/${deviceId}/daily`),
  rate: (): Promise<DeviceRate[]> => request("/stats/rate"),
  bandwidth: (): Promise<BandwidthSnapshot> => request("/bandwidth"),
  changelog: (page = 1, perPage = 10): Promise<ChangelogResponse> =>
    request(`/changelog?page=${page}&per_page=${perPage}`),
  logs: (limit = 200, offset = 0, level = ""): Promise<LogsResponse> =>
    request(`/logs?limit=${limit}&offset=${offset}${level ? `&level=${level}` : ""}`),
  listSites: (): Promise<SiteWithStats[]> => request("/sites"),
  getSite: (id: number): Promise<SiteDetail> => request(`/sites/${id}`),
  deleteSite: (id: number) => request(`/sites/${id}`, { method: "DELETE" }),
  deleteSiteDomain: (id: number, domain: string) =>
    request(`/sites/${id}/domains/${encodeURIComponent(domain)}`, { method: "DELETE" }),

  // Config service (notifications + services)
  listNotifications: (): Promise<Notification[]> => configRequest("/notifications"),
  createNotification: (data: { type: string; title: string; message?: string; action?: any; beta_only?: boolean; expires_at?: string }): Promise<Notification> =>
    configRequest("/notifications", { method: "POST", body: JSON.stringify(data) }),
  deleteNotification: (id: string) =>
    configRequest(`/notifications/${id}`, { method: "DELETE" }),
  updateNotification: (id: string, data: { active?: boolean; title?: string; message?: string }) =>
    configRequest(`/notifications/${id}`, { method: "PATCH", body: JSON.stringify(data) }),
  getDeliveries: (id: string): Promise<NotificationDelivery[]> =>
    configRequest(`/notifications/${id}/deliveries`),
  topology: (): Promise<TopologySnapshot> => request("/topology"),
  getServices: (): Promise<ServiceConfigMap> => configRequest("/services"),
  setServices: (data: ServiceConfigMap) =>
    configRequest("/services", { method: "PUT", body: JSON.stringify(data) }),
};
