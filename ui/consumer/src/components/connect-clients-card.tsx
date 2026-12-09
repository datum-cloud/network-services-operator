import { DetailCard } from './detail-card';
import { StatusBadge } from './status-badge';
import { useConnectClients } from '../lib/api';
import { connectReasonToLabel, type ConnectClient } from '../schema';
import { DateTime } from '@datum-cloud/datum-ui/date-time';
import { Icon } from '@datum-cloud/datum-ui/icons';
import { Text } from '@datum-cloud/datum-ui/typography';
import { MapPinIcon, MonitorSmartphoneIcon } from 'lucide-react';

function ClientStatus({ client }: { client: ConnectClient }) {
  if (client.authorized) {
    return (
      <span className="flex items-center gap-2">
        <StatusBadge type="success">Authorized</StatusBadge>
        {client.authorizedSince && (
          <Text size="xs" textColor="muted">
            since <DateTime date={client.authorizedSince} variant="absolute" />
          </Text>
        )}
      </span>
    );
  }
  return (
    <span className="flex flex-col items-start gap-1">
      <StatusBadge type={client.reason ? 'warning' : 'muted'}>{connectReasonToLabel(client.reason)}</StatusBadge>
      {client.message && (
        <Text size="xs" textColor="muted">
          {client.message}
        </Text>
      )}
    </span>
  );
}

function ClientRow({ client }: { client: ConnectClient }) {
  return (
    <li
      data-testid="networking-plugin-connect-client"
      className="flex flex-col gap-2 px-4 py-3 sm:flex-row sm:items-center sm:justify-between">
      <span className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1">
        <Text size="sm" weight="medium">
          {client.connectorName}
        </Text>
        <Text size="xs" textColor="muted" className="font-mono">
          {client.addressRange ?? '—'}
        </Text>
        {client.region && (
          <Text size="xs" textColor="muted" className="flex items-center gap-1">
            <Icon icon={MapPinIcon} size={12} />
            {client.region}
          </Text>
        )}
      </span>
      <ClientStatus client={client} />
    </li>
  );
}

export function ConnectClientsCard({
  projectId,
  networkName,
}: {
  projectId: string | undefined;
  networkName: string;
}) {
  const { data: clients } = useConnectClients(projectId, networkName);
  if (!clients) return null;

  return (
    <div className="flex flex-col gap-2">
      <DetailCard icon={MonitorSmartphoneIcon} title="Connect clients" testId="networking-plugin-connect-clients">
        {clients.length > 0 ? (
          <ul className="divide-border flex flex-col divide-y">
            {clients.map((client) => (
              <ClientRow key={client.uid} client={client} />
            ))}
          </ul>
        ) : (
          <Text as="p" size="sm" textColor="muted" className="px-4 py-3">
            No clients are authorized on this network yet.
          </Text>
        )}
      </DetailCard>
      <Text as="p" size="xs" textColor="muted">
        Shows clients authorized to join this network, not live sessions.
      </Text>
    </div>
  );
}
