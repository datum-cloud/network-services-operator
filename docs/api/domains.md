# API Reference

Packages:

- [networking.datumapis.com/v1alpha](#networkingdatumapiscomv1alpha)

# networking.datumapis.com/v1alpha

Resource Types:

- [Domain](#domain)




## Domain
<sup><sup>[↩ Parent](#networkingdatumapiscomv1alpha )</sup></sup>






Domain represents a domain name in the Datum system

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
      <td><b>apiVersion</b></td>
      <td>string</td>
      <td>networking.datumapis.com/v1alpha</td>
      <td>true</td>
      </tr>
      <tr>
      <td><b>kind</b></td>
      <td>string</td>
      <td>Domain</td>
      <td>true</td>
      </tr>
      <tr>
      <td><b><a href="https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.27/#objectmeta-v1-meta">metadata</a></b></td>
      <td>object</td>
      <td>Refer to the Kubernetes API documentation for the fields of the `metadata` field.</td>
      <td>true</td>
      </tr><tr>
        <td><b><a href="#domainspec">spec</a></b></td>
        <td>object</td>
        <td>
          DomainSpec defines the desired state of Domain<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b><a href="#domainstatus">status</a></b></td>
        <td>object</td>
        <td>
          DomainStatus defines the observed state of Domain<br/>
          <br/>
            <i>Default</i>: map[conditions:[map[lastTransitionTime:1970-01-01T00:00:00Z message:Waiting for controller reason:Pending status:Unknown type:Verified] map[lastTransitionTime:1970-01-01T00:00:00Z message:Waiting for controller reason:Pending status:Unknown type:VerifiedDNS] map[lastTransitionTime:1970-01-01T00:00:00Z message:Waiting for controller reason:Pending status:Unknown type:VerifiedHTTP]]]<br/>
        </td>
        <td>false</td>
      </tr></tbody>
</table>


### Domain.spec
<sup><sup>[↩ Parent](#domain)</sup></sup>



DomainSpec defines the desired state of Domain

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b>domainName</b></td>
        <td>string</td>
        <td>
          DomainName is the fully qualified domain name (FQDN) to be managed<br/>
          <br/>
            <i>Validations</i>:<li>oldSelf == '' || self == oldSelf: A domain name is immutable and cannot be changed after creation</li><li>self.indexOf('.') != -1: Must have at least two segments separated by dots</li>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>desiredRegistrationRefreshAttempt</b></td>
        <td>string</td>
        <td>
          DesiredRegistrationRefreshAttempt is the desired time of the next registration refresh attempt.
A requested refresh runs no sooner than 5 minutes after the previous refresh attempt; an
earlier request is held until then.<br/>
          <br/>
            <i>Validations</i>:<li>oldSelf == null || self == null || self == oldSelf || self >= oldSelf + duration('5m'): must be at least 5m after the previous desiredRegistrationRefreshAttempt when changed</li>
            <i>Format</i>: date-time<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>desiredVerificationRefreshAttempt</b></td>
        <td>string</td>
        <td>
          DesiredVerificationRefreshAttempt is the desired time of the next verification refresh attempt.<br/>
          <br/>
            <i>Validations</i>:<li>oldSelf == null || self == null || self == oldSelf || self >= oldSelf + duration('5m'): must be at least 5m after the previous desiredVerificationRefreshAttempt when changed</li>
            <i>Format</i>: date-time<br/>
        </td>
        <td>false</td>
      </tr></tbody>
</table>


### Domain.status
<sup><sup>[↩ Parent](#domain)</sup></sup>



DomainStatus defines the observed state of Domain

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b>apex</b></td>
        <td>boolean</td>
        <td>
          Apex is true when spec.domainName is the registered domain (eTLD+1).<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b><a href="#domainstatusconditionsindex">conditions</a></b></td>
        <td>[]object</td>
        <td>
          <br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b><a href="#domainstatusnameserversindex">nameservers</a></b></td>
        <td>[]object</td>
        <td>
          Nameservers lists the authoritative NS for the *effective* domain name:
- If Apex == true: taken from RDAP for the registered domain (eTLD+1)
- If Apex == false: taken from DNS delegation for the subdomain; falls back to apex NS if no cut<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b><a href="#domainstatusregistration">registration</a></b></td>
        <td>object</td>
        <td>
          Registration represents the registration information for a domain<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b><a href="#domainstatusverification">verification</a></b></td>
        <td>object</td>
        <td>
          DomainVerificationStatus represents the verification status of a domain<br/>
        </td>
        <td>false</td>
      </tr></tbody>
</table>


### Domain.status.conditions[index]
<sup><sup>[↩ Parent](#domainstatus)</sup></sup>



Condition contains details for one aspect of the current state of this API Resource.

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b>lastTransitionTime</b></td>
        <td>string</td>
        <td>
          lastTransitionTime is the last time the condition transitioned from one status to another.
This should be when the underlying condition changed.  If that is not known, then using the time when the API field changed is acceptable.<br/>
          <br/>
            <i>Format</i>: date-time<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>message</b></td>
        <td>string</td>
        <td>
          message is a human readable message indicating details about the transition.
This may be an empty string.<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>reason</b></td>
        <td>string</td>
        <td>
          reason contains a programmatic identifier indicating the reason for the condition's last transition.
Producers of specific condition types may define expected values and meanings for this field,
and whether the values are considered a guaranteed API.
The value should be a CamelCase string.
This field may not be empty.<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>status</b></td>
        <td>enum</td>
        <td>
          status of the condition, one of True, False, Unknown.<br/>
          <br/>
            <i>Enum</i>: True, False, Unknown<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>type</b></td>
        <td>string</td>
        <td>
          type of condition in CamelCase or in foo.example.com/CamelCase.<br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>observedGeneration</b></td>
        <td>integer</td>
        <td>
          observedGeneration represents the .metadata.generation that the condition was set based upon.
For instance, if .metadata.generation is currently 12, but the .status.conditions[x].observedGeneration is 9, the condition is out of date
with respect to the current state of the instance.<br/>
          <br/>
            <i>Format</i>: int64<br/>
            <i>Minimum</i>: 0<br/>
        </td>
        <td>false</td>
      </tr></tbody>
</table>


### Domain.status.nameservers[index]
<sup><sup>[↩ Parent](#domainstatus)</sup></sup>





<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b>hostname</b></td>
        <td>string</td>
        <td>
          <br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b><a href="#domainstatusnameserversindexipsindex">ips</a></b></td>
        <td>[]object</td>
        <td>
          <br/>
        </td>
        <td>false</td>
      </tr></tbody>
</table>


### Domain.status.nameservers[index].ips[index]
<sup><sup>[↩ Parent](#domainstatusnameserversindex)</sup></sup>



NameserverIP captures per-address provenance for a nameserver.

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b>address</b></td>
        <td>string</td>
        <td>
          <br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>registrantName</b></td>
        <td>string</td>
        <td>
          <br/>
        </td>
        <td>false</td>
      </tr></tbody>
</table>


### Domain.status.registration
<sup><sup>[↩ Parent](#domainstatus)</sup></sup>



Registration represents the registration information for a domain

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b><a href="#domainstatusregistrationabuse">abuse</a></b></td>
        <td>object</td>
        <td>
          Abuse / support contacts (registrar/registry)<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b><a href="#domainstatusregistrationcontacts">contacts</a></b></td>
        <td>object</td>
        <td>
          Contacts (minimal, non-PII summary if available)<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>createdAt</b></td>
        <td>string</td>
        <td>
          Lifecycle<br/>
          <br/>
            <i>Format</i>: date-time<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b><a href="#domainstatusregistrationdnssec">dnssec</a></b></td>
        <td>object</td>
        <td>
          DNSSEC (from RDAP secureDNS, with WHOIS fallback when parsable)<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>domain</b></td>
        <td>string</td>
        <td>
          Identity & provenance<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>expiresAt</b></td>
        <td>string</td>
        <td>
          <br/>
          <br/>
            <i>Format</i>: date-time<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>handle</b></td>
        <td>string</td>
        <td>
          <br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>lastRefreshAttempt</b></td>
        <td>string</td>
        <td>
          <br/>
          <br/>
            <i>Format</i>: date-time<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>nextRefreshAttempt</b></td>
        <td>string</td>
        <td>
          <br/>
          <br/>
            <i>Format</i>: date-time<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b><a href="#domainstatusregistrationregistrar">registrar</a></b></td>
        <td>object</td>
        <td>
          <br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b><a href="#domainstatusregistrationregistry">registry</a></b></td>
        <td>object</td>
        <td>
          <br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>registryDomainID</b></td>
        <td>string</td>
        <td>
          <br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>source</b></td>
        <td>string</td>
        <td>
          <br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>statuses</b></td>
        <td>[]string</td>
        <td>
          Raw statuses that will either be rdap rfc8056 or whois EPP status strings<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>updatedAt</b></td>
        <td>string</td>
        <td>
          <br/>
          <br/>
            <i>Format</i>: date-time<br/>
        </td>
        <td>false</td>
      </tr></tbody>
</table>


### Domain.status.registration.abuse
<sup><sup>[↩ Parent](#domainstatusregistration)</sup></sup>



Abuse / support contacts (registrar/registry)

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b>email</b></td>
        <td>string</td>
        <td>
          <br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>phone</b></td>
        <td>string</td>
        <td>
          <br/>
        </td>
        <td>false</td>
      </tr></tbody>
</table>


### Domain.status.registration.contacts
<sup><sup>[↩ Parent](#domainstatusregistration)</sup></sup>



Contacts (minimal, non-PII summary if available)

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b><a href="#domainstatusregistrationcontactsadmin">admin</a></b></td>
        <td>object</td>
        <td>
          <br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b><a href="#domainstatusregistrationcontactsregistrant">registrant</a></b></td>
        <td>object</td>
        <td>
          <br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b><a href="#domainstatusregistrationcontactstech">tech</a></b></td>
        <td>object</td>
        <td>
          <br/>
        </td>
        <td>false</td>
      </tr></tbody>
</table>


### Domain.status.registration.contacts.admin
<sup><sup>[↩ Parent](#domainstatusregistrationcontacts)</sup></sup>





<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b>email</b></td>
        <td>string</td>
        <td>
          <br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>organization</b></td>
        <td>string</td>
        <td>
          <br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>phone</b></td>
        <td>string</td>
        <td>
          <br/>
        </td>
        <td>false</td>
      </tr></tbody>
</table>


### Domain.status.registration.contacts.registrant
<sup><sup>[↩ Parent](#domainstatusregistrationcontacts)</sup></sup>





<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b>email</b></td>
        <td>string</td>
        <td>
          <br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>organization</b></td>
        <td>string</td>
        <td>
          <br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>phone</b></td>
        <td>string</td>
        <td>
          <br/>
        </td>
        <td>false</td>
      </tr></tbody>
</table>


### Domain.status.registration.contacts.tech
<sup><sup>[↩ Parent](#domainstatusregistrationcontacts)</sup></sup>





<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b>email</b></td>
        <td>string</td>
        <td>
          <br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>organization</b></td>
        <td>string</td>
        <td>
          <br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>phone</b></td>
        <td>string</td>
        <td>
          <br/>
        </td>
        <td>false</td>
      </tr></tbody>
</table>


### Domain.status.registration.dnssec
<sup><sup>[↩ Parent](#domainstatusregistration)</sup></sup>



DNSSEC (from RDAP secureDNS, with WHOIS fallback when parsable)

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b><a href="#domainstatusregistrationdnssecdsindex">ds</a></b></td>
        <td>[]object</td>
        <td>
          <br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>enabled</b></td>
        <td>boolean</td>
        <td>
          <br/>
        </td>
        <td>false</td>
      </tr></tbody>
</table>


### Domain.status.registration.dnssec.ds[index]
<sup><sup>[↩ Parent](#domainstatusregistrationdnssec)</sup></sup>





<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b>algorithm</b></td>
        <td>integer</td>
        <td>
          <br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>digest</b></td>
        <td>string</td>
        <td>
          <br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>digestType</b></td>
        <td>integer</td>
        <td>
          <br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>keyTag</b></td>
        <td>integer</td>
        <td>
          <br/>
        </td>
        <td>true</td>
      </tr></tbody>
</table>


### Domain.status.registration.registrar
<sup><sup>[↩ Parent](#domainstatusregistration)</sup></sup>





<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b>ianaID</b></td>
        <td>string</td>
        <td>
          <br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>name</b></td>
        <td>string</td>
        <td>
          <br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>url</b></td>
        <td>string</td>
        <td>
          <br/>
        </td>
        <td>false</td>
      </tr></tbody>
</table>


### Domain.status.registration.registry
<sup><sup>[↩ Parent](#domainstatusregistration)</sup></sup>





<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b>name</b></td>
        <td>string</td>
        <td>
          <br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>url</b></td>
        <td>string</td>
        <td>
          <br/>
        </td>
        <td>false</td>
      </tr></tbody>
</table>


### Domain.status.verification
<sup><sup>[↩ Parent](#domainstatus)</sup></sup>



DomainVerificationStatus represents the verification status of a domain

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b><a href="#domainstatusverificationdnsrecord">dnsRecord</a></b></td>
        <td>object</td>
        <td>
          DNSVerificationRecord represents a DNS record required for verification<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b><a href="#domainstatusverificationhttptoken">httpToken</a></b></td>
        <td>object</td>
        <td>
          <br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>lastVerificationAttempt</b></td>
        <td>string</td>
        <td>
          <br/>
          <br/>
            <i>Format</i>: date-time<br/>
        </td>
        <td>false</td>
      </tr><tr>
        <td><b>nextVerificationAttempt</b></td>
        <td>string</td>
        <td>
          <br/>
          <br/>
            <i>Format</i>: date-time<br/>
        </td>
        <td>false</td>
      </tr></tbody>
</table>


### Domain.status.verification.dnsRecord
<sup><sup>[↩ Parent](#domainstatusverification)</sup></sup>



DNSVerificationRecord represents a DNS record required for verification

<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b>content</b></td>
        <td>string</td>
        <td>
          <br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>name</b></td>
        <td>string</td>
        <td>
          <br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>type</b></td>
        <td>string</td>
        <td>
          <br/>
        </td>
        <td>true</td>
      </tr></tbody>
</table>


### Domain.status.verification.httpToken
<sup><sup>[↩ Parent](#domainstatusverification)</sup></sup>





<table>
    <thead>
        <tr>
            <th>Name</th>
            <th>Type</th>
            <th>Description</th>
            <th>Required</th>
        </tr>
    </thead>
    <tbody><tr>
        <td><b>body</b></td>
        <td>string</td>
        <td>
          <br/>
        </td>
        <td>true</td>
      </tr><tr>
        <td><b>url</b></td>
        <td>string</td>
        <td>
          <br/>
        </td>
        <td>true</td>
      </tr></tbody>
</table>
