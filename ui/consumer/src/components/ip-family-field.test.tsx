import { IpFamilyField } from './ip-family-field';
import {
  deriveIpv4Availability,
  IPV4_COPY,
  type Ipv4Availability,
  ipv4InUseMessage,
  ipv4LocationsWarning,
} from '../lib/ipv4-quota';
import { IPV4_VERDICTS } from '../test/portal-host';
import { Form } from '@datum-cloud/datum-ui/form';
import { ConformAdapter } from '@datum-cloud/datum-ui/form/adapters/conform';
import { fireEvent, render, screen, within } from '@testing-library/react';
import { StrictMode } from 'react';
import { describe, expect, it, vi } from 'vitest';
import { z } from 'zod';

const schema = z.object({ ipv4: z.boolean().optional() });

function renderField(
  availability: Ipv4Availability,
  props: { locations?: number; hasIpv4?: boolean; ipv4?: boolean } = {}
) {
  const onRequest = vi.fn();
  const onSubmit = vi.fn();
  render(
    <StrictMode>
      <ConformAdapter>
        <Form.Root schema={schema} defaultValues={{ ipv4: props.ipv4 ?? false }} onSubmit={onSubmit}>
          <IpFamilyField
            availability={availability}
            onRequest={onRequest}
            locations={props.locations}
            hasIpv4={props.hasIpv4}
          />
          <button type="submit">Submit</button>
        </Form.Root>
      </ConformAdapter>
    </StrictMode>
  );
  return { onRequest, onSubmit };
}

const ipv6Only = () => screen.getByRole('radio', { name: IPV4_COPY.ipv6OnlyLabel });
const dualStack = () => screen.getByRole('radio', { name: IPV4_COPY.dualStackLabel });
const available = deriveIpv4Availability(IPV4_VERDICTS.available);

describe('IpFamilyField', () => {
  it('offers two cards in a labelled radio group, IPv6 only selected by default', () => {
    renderField(available);
    const group = screen.getByRole('radiogroup', { name: IPV4_COPY.sectionLabel });
    expect(within(group).getAllByRole('radio')).toHaveLength(2);
    expect(ipv6Only()).toBeChecked();
    expect(ipv6Only()).toHaveAccessibleDescription(IPV4_COPY.ipv6OnlyDescription);
    expect(dualStack()).toBeEnabled();
    expect(dualStack()).not.toBeChecked();
    expect(dualStack()).toHaveAccessibleDescription(IPV4_COPY.dualStackDescription);
    expect(screen.queryByRole('button', { name: IPV4_COPY.requestAction })).not.toBeInTheDocument();
  });

  it('submits the selected card as one form value', async () => {
    const { onSubmit } = renderField(available);
    fireEvent.click(dualStack());
    expect(dualStack()).toBeChecked();
    expect(ipv6Only()).not.toBeChecked();
    fireEvent.click(screen.getByRole('button', { name: 'Submit' }));
    await vi.waitFor(() => expect(onSubmit).toHaveBeenCalled());
    expect(onSubmit.mock.calls[0][0]).toMatchObject({ ipv4: true });

    fireEvent.click(ipv6Only());
    fireEvent.click(screen.getByRole('button', { name: 'Submit' }));
    await vi.waitFor(() => expect(onSubmit).toHaveBeenCalledTimes(2));
    expect(onSubmit.mock.calls[1][0].ipv4).toBeFalsy();
  });

  it('dims IPv4 with no message or action while loading', () => {
    renderField(deriveIpv4Availability(IPV4_VERDICTS.loading));
    expect(dualStack()).toBeDisabled();
    expect(ipv6Only()).toBeEnabled();
    expect(screen.queryByText(IPV4_COPY.noAllocation)).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: IPV4_COPY.requestAction })).not.toBeInTheDocument();
  });

  it.each([
    ['missing or unreadable', IPV4_VERDICTS.missing, IPV4_COPY.noAllocation],
    ['zero allowed', IPV4_VERDICTS.noAllocation, IPV4_COPY.noAllocation],
    ['used up', IPV4_VERDICTS.usedUp, ipv4InUseMessage(1)],
  ] as const)('dims IPv4 and explains it below the cards: %s', (_, verdict, reason) => {
    const { onRequest } = renderField(deriveIpv4Availability(verdict));
    expect(dualStack()).toBeDisabled();
    expect(screen.getByText(reason)).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: IPV4_COPY.requestAction }));
    expect(onRequest).toHaveBeenCalledOnce();
    expect(dualStack()).not.toBeChecked();
  });

  it('counts addresses in use', () => {
    expect(ipv4InUseMessage(2)).toBe('This project is already using both of its IPv4 addresses. To add IPv4 here, request another address.');
    expect(ipv4InUseMessage(1)).toBe('This project is already using its only IPv4 address. To add IPv4 here, request another address.');
    expect(ipv4InUseMessage(3)).toBe('This project is already using all 3 of its IPv4 addresses. To add IPv4 here, request another address.');
  });

  it('warns below the cards only once IPv4 is selected for more locations than addresses left', () => {
    const { onRequest } = renderField(available, { locations: 3 });
    expect(screen.queryByText(ipv4LocationsWarning(3, 1))).not.toBeInTheDocument();
    fireEvent.click(dualStack());
    expect(screen.getByText(ipv4LocationsWarning(3, 1))).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: IPV4_COPY.requestAction }));
    expect(onRequest).toHaveBeenCalledOnce();
  });

  it('doesn’t warn when every location can get an address', () => {
    renderField(available, { locations: 1, ipv4: true });
    expect(dualStack()).toBeChecked();
    expect(screen.queryByRole('button', { name: IPV4_COPY.requestAction })).not.toBeInTheDocument();
  });

  it('keeps an address’s existing IPv4 selected and changeable whatever the quota says', () => {
    renderField(deriveIpv4Availability(IPV4_VERDICTS.usedUp), { hasIpv4: true, ipv4: true, locations: 3 });
    expect(dualStack()).toBeEnabled();
    expect(dualStack()).toBeChecked();
    expect(screen.queryByText(ipv4InUseMessage(1))).not.toBeInTheDocument();
    expect(screen.queryByText(/won’t get an IPv4 address/)).not.toBeInTheDocument();
    fireEvent.click(ipv6Only());
    expect(ipv6Only()).toBeChecked();
  });

  it('words the warning for one or several addresses left', () => {
    expect(ipv4LocationsWarning(3, 1)).toContain('1 public IPv4 address left');
    expect(ipv4LocationsWarning(4, 2)).toContain('2 public IPv4 addresses left');
  });
});
