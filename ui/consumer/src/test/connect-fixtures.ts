import type {
  RawConnectGatewayPlacement,
  RawConnectNetworkBinding,
  RawConnector,
  RawServiceEntitlement,
} from '../adapter';

export const CONNECT_ENTITLEMENT: RawServiceEntitlement = {
  spec: { serviceRef: { name: 'connect-datumapis-com' } },
  status: { phase: 'Active', serviceName: 'connect.datumapis.com' },
};

export const COMPUTE_ENTITLEMENT: RawServiceEntitlement = {
  spec: { serviceRef: { name: 'compute' } },
  status: { phase: 'Active', serviceName: 'compute.datumapis.com' },
};

export function binding(
  name: string,
  networkRef: string,
  overrides: { connectorRef?: string; ready?: { status: 'True' | 'False' | 'Unknown'; reason: string; message: string; lastTransitionTime: string } | null; expectedPrefix?: string; placement?: string } = {}
): RawConnectNetworkBinding {
  const ready =
    overrides.ready === undefined
      ? {
          status: 'True' as const,
          reason: 'Authorized',
          message: "the gateway accepts this Connector's key for the network",
          lastTransitionTime: '2026-12-09T01:33:08Z',
        }
      : overrides.ready;
  return {
    metadata: { name, uid: `${name}-uid`, namespace: 'default', creationTimestamp: '2026-12-09T01:29:17Z' },
    spec: { connectorRef: overrides.connectorRef ?? 'poc-connector', gatewayRef: 'poc-gateway', networkRef },
    status: {
      conditions: ready ? [{ type: 'Ready', observedGeneration: 1, ...ready }] : [],
      networkPlan: ready?.status === 'True' ? { expectedPrefix: overrides.expectedPrefix ?? 'fd20:0:3d::3:0:0/96' } : undefined,
      selectedPlacementRef: ready?.status === 'True' ? (overrides.placement ?? 'poc-gateway-us-central-1') : undefined,
    },
  };
}

export function connector(name: string): RawConnector {
  return {
    metadata: { name, uid: `${name}-uid`, namespace: 'default' },
    status: {
      conditions: [
        { type: 'Accepted', status: 'True', reason: 'Accepted', message: 'Connector class and identity are valid' },
        { type: 'Ready', status: 'True', reason: 'Configured', message: 'Connector identity and class are valid' },
      ],
    },
  };
}

export function placement(name: string, location: string): RawConnectGatewayPlacement {
  return {
    metadata: {
      name,
      namespace: 'default',
      labels: { 'connect.datum.net/gateway': 'poc-gateway', 'topology.datum.net/location': location },
    },
    spec: { locationRef: location },
    status: {
      metro: location,
      conditions: [{ type: 'Ready', status: 'True', reason: 'EndpointReady', message: 'managed endpoint verified' }],
    },
  };
}

export const POC_BINDING = binding('poc-binding', 'kevnett');
export const POC_CONNECTOR = connector('poc-connector');
export const POC_PLACEMENT = placement('poc-gateway-us-central-1', 'us-central-1');

export interface ConnectFixture {
  entitlements: RawServiceEntitlement[] | number;
  bindings: RawConnectNetworkBinding[] | number;
  connectors: RawConnector[];
  placements: RawConnectGatewayPlacement[];
}

export function connectFixtureResponse(fixture: ConnectFixture, url: string): { status: number; body: unknown } | undefined {
  const list = (items: unknown[] | number) =>
    typeof items === 'number' ? { status: items, body: { kind: 'Status', code: items } } : { status: 200, body: { items } };
  if (url.includes('/serviceentitlements')) return list(fixture.entitlements);
  if (url.includes('/connectnetworkbindings')) return list(fixture.bindings);
  if (url.includes('/connect.datumapis.com/v1alpha1/namespaces/default/connectors')) return list(fixture.connectors);
  if (url.includes('/connectgatewayplacements')) return list(fixture.placements);
  return undefined;
}
