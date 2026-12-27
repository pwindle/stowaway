// How to get an account and the details that Stowaway asks for, for people who
// have never done it. Checked against the providers' own instructions.
import { h } from './dom.js';
import { external } from './storage.js';

export const CHECKED = '27 December 2026';

// fields: what the provider calls it, and where it is.
export const guides = {
  b2: {
    short: 'Backblaze B2', bill: 'You pay for what you store. The first 10 GB are free. No minimum.',
    need: 'An email address and a phone number. No payment card is needed to sign up, but you need one to store more than the free part.',
    steps: [
      ['Create the account. Open the link in the email they send you, and choose the data region closest to you.', 'https://www.backblaze.com/sign-up/cloud-storage', 'Open the sign-up page'],
      ['Sign in. On the left you should see “B2 Cloud Storage”. If you do not: open the menu at the top right, then My Settings, and tick B2 Cloud Storage under Enabled Products.', 'https://secure.backblaze.com/user_signin.htm', 'Open the sign-in page'],
      ['On the left, choose Buckets, then Create a Bucket. A bucket is a folder for your backup. Give it a name nobody else would use, such as your name and some numbers. Choose Private, and leave Object Lock off.'],
      ['The new bucket shows a line called Endpoint. Copy it into the first box below, and the name of the bucket into the second.'],
      ['On the left, choose Application Keys, then Add a New Application Key. Choose your bucket, Read and Write, and tick Allow List All Bucket Names. Then Create New Key.'],
      ['Copy the keyID and the applicationKey into the last two boxes. The applicationKey is shown only once, so do it now.'],
    ],
    fields: {
      endpoint: ['Endpoint', 'It looks like s3.us-west-004.backblazeb2.com.'], bucket: ['Name of the bucket', ''],
      access_key: ['keyID', ''], secret_key: ['applicationKey', ''],
    },
  },
  'idrive-e2': {
    short: 'IDrive e2', bill: 'At least $6 a month, which covers the first 1 TB, even if you store less.',
    need: 'An email address. They may also ask for a payment card, at the latest when the free trial is used up.',
    steps: [
      ['Create the account.', 'https://console.idrivee2.com/signup', 'Open the sign-up page'],
      ['On the Dashboard, pick the Region closest to you from the list, and choose Enable.'],
      ['Choose Create Bucket. A bucket is a folder for your backup. Give it a name nobody else would use, such as your name and some numbers.'],
      ['Under Enabled regions there is an address, the endpoint. Copy it into the first box below, and the name of the bucket into the second.'],
      ['Open Access Key and choose Create Access Key. Pick the same region, Read and write, and your bucket. Look at the expiry date: if the key expires, your backups stop, so choose none or the latest one possible.'],
      ['Copy the Access Key ID and the Secret Access Key into the last two boxes. They are shown only once, so do it now.'],
    ],
    fields: {
      endpoint: ['Endpoint', 'The address shown for your region.'], bucket: ['Name of the bucket', ''],
      access_key: ['Access Key ID', ''], secret_key: ['Secret Access Key', ''],
    },
  },
  'hetzner-storagebox': {
    short: 'Hetzner Storage Box', bill: 'A fixed price for a fixed size. When it is full, backups stop until you choose a larger one. Tax is added.',
    need: 'An email and billing address. Hetzner may ask for an identity document or a prepayment before the first order.',
    steps: [
      ['Create the account and open the link in the email they send you.', 'https://accounts.hetzner.com/login', 'Open the sign-up page'],
      ['In the console, open a project, choose Storage Boxes, then Create Storage Box.', 'https://console.hetzner.com/', 'Open the console'],
      ['Choose a location, and a type that is larger than your backup. Set a password and keep it: it is not shown again.'],
      ['Turn on both SSH Support and External Reachability. Without them Stowaway cannot reach the box from your home.'],
      ['Give it a name and choose Create & Buy now. This is the moment you order it.'],
      ['Enter the user name, which looks like u123456, and the password below. New settings can take a few minutes to work.'],
    ],
    fields: { user: ['User name', 'It looks like u123456.'], password: ['Password', 'The one you set for the Storage Box.'] },
  },
};

export function guideSteps(id) {
  const g = guides[id];
  return h('div', { class: 'guide' },
    h('p', h('strong', 'What you need: '), g.need),
    h('p', h('strong', 'What it costs: '), g.bill, ' You pay them directly, not Stowaway.'),
    h('ol', { class: 'guide-steps' }, g.steps.map(([text, url, label]) => h('li', h('p', text), url && h('p', external(url, label))))),
    h('p', { class: 'help' }, `Checked against their own instructions on ${CHECKED}. If a button has another name now, look for a similar one.`));
}
