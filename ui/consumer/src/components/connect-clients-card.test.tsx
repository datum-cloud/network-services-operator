import { ConnectClientsCard } from './connect-clients-card';
import {
  binding,
  COMPUTE_ENTITLEMENT,
  CONNECT_ENTITLEMENT,
  connectFixtureResponse,
  connector,
  placement,
  POC_BINDING,
  POC_CONNECTOR,
  POC_PLACEMENT,
  type ConnectFixture,
} from '../test/connect-fixtures';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';

const originalFetch = globalThis.fetch;

afterEach(() => {
  globalThis.fetch = originalFetch;
  vi.restoreAllMocks();
});

const LIVE: ConnectFixture = {
  entitlements: [COMPUTE_ENTITLEMENT, CONNECT_ENTITLEMENT],
  bindings: [POC_BINDING],
  connectors: [POC_CONNECTOR],
  placements: [POC_PLACEMENT],
};

function serve(fixture: ConnectFixture) {
  const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
    const response = connectFixtureResponse(fixture, String(input)) ?? { status: 404, body: {} };
    return { ok: response.status < 400, status: response.status, json: async () => response.body } as Response;
  });
  globalThis.fetch = fetchMock as unknown as typeof fetch;
  return fetchMock;
}

function renderCard(networkName = 'kevnett') {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <ConnectClientsCard projectId="project-zdhcz" networkName={networkName} />
    </QueryClientProvider>
  );
}

async function settled(fetchMock: ReturnType<typeof serve>, calls: number) {
  await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(calls));
  await new Promise((resolve) => setTimeout(resolve, 0));
}

describe('ConnectClientsCard', () => {
  it('lists the bindings for this network joined to their connector and region', async () => {
    serve(LIVE);
    renderCard();

    const row = within(await screen.findByTestId('networking-plugin-connect-client'));
    expect(row.getByText('poc-connector')).toBeInTheDocument();
    expect(row.getByText('fd20:0:3d::3:0:0/96')).toBeInTheDocument();
    expect(row.getByText('us-central-1')).toBeInTheDocument();
    expect(row.getByText('Authorized')).toBeInTheDocument();
    expect(row.getByText(/since/)).toBeInTheDocument();
    expect(screen.queryByText(/connected/i)).not.toBeInTheDocument();
    expect(screen.getByText('Shows clients authorized to join this network, not live sessions.')).toBeInTheDocument();
  });

  it("leaves out other networks' bindings", async () => {
    serve({
      ...LIVE,
      bindings: [POC_BINDING, binding('laptop-binding', 'other-net', { connectorRef: 'laptop' })],
      connectors: [POC_CONNECTOR, connector('laptop')],
    });
    renderCard();

    await screen.findByText('poc-connector');
    expect(screen.getAllByTestId('networking-plugin-connect-client')).toHaveLength(1);
    expect(screen.queryByText('laptop')).not.toBeInTheDocument();
  });

  it('shows the reason a binding is not authorized', async () => {
    serve({
      ...LIVE,
      bindings: [
        binding('poc-binding', 'kevnett', {
          ready: {
            status: 'False',
            reason: 'PolicyDenied',
            message: 'no ConnectConnectionPolicy allows this connector',
            lastTransitionTime: '2026-12-09T01:30:00Z',
          },
        }),
      ],
    });
    renderCard();

    const row = within(await screen.findByTestId('networking-plugin-connect-client'));
    expect(row.getByText('Policy denied')).toBeInTheDocument();
    expect(row.getByText('no ConnectConnectionPolicy allows this connector')).toBeInTheDocument();
    expect(row.queryByText('Authorized')).not.toBeInTheDocument();
  });

  it('shows a binding with no Ready condition as waiting for authorization', async () => {
    serve({ ...LIVE, bindings: [binding('poc-binding', 'kevnett', { ready: null })] });
    renderCard();

    const row = within(await screen.findByTestId('networking-plugin-connect-client'));
    expect(row.getByText('Waiting for authorization')).toBeInTheDocument();
    expect(row.queryByText('Authorized')).not.toBeInTheDocument();
  });

  it('shows an empty state when Connect is enabled but nothing targets this network', async () => {
    serve({ ...LIVE, bindings: [binding('laptop-binding', 'other-net')] });
    renderCard();

    expect(await screen.findByText('No clients are authorized on this network yet.')).toBeInTheDocument();
  });

  it('hides the card when the project does not have Connect enabled', async () => {
    const fetchMock = serve({ ...LIVE, entitlements: [COMPUTE_ENTITLEMENT] });
    renderCard();

    await settled(fetchMock, 1);
    expect(screen.queryByTestId('networking-plugin-connect-clients')).not.toBeInTheDocument();
  });

  it.each([
    ['forbidden', 403],
    ['not served', 404],
  ])('hides the card when the binding list is %s', async (_label, status) => {
    const fetchMock = serve({ ...LIVE, bindings: status });
    renderCard();

    await settled(fetchMock, 2);
    expect(screen.queryByTestId('networking-plugin-connect-clients')).not.toBeInTheDocument();
  });

  it('hides the card when entitlements cannot be read', async () => {
    const fetchMock = serve({ ...LIVE, entitlements: 403 });
    renderCard();

    await settled(fetchMock, 1);
    expect(screen.queryByTestId('networking-plugin-connect-clients')).not.toBeInTheDocument();
  });

  it('still lists a binding whose placement is unknown', async () => {
    serve({ ...LIVE, placements: [placement('elsewhere', 'eu-west-1')] });
    renderCard();

    const row = within(await screen.findByTestId('networking-plugin-connect-client'));
    expect(row.getByText('poc-connector')).toBeInTheDocument();
    expect(row.queryByText('eu-west-1')).not.toBeInTheDocument();
  });
});
