/*
Copyright (C) 2025 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/

import { API } from '../../../helpers';
import {
  CHANNEL_PRICING_IMPORT_OPTION,
  CHANNEL_PRICING_IMPORT_ROUTES,
} from '../../../constants/channel-pricing.constants';

const getResponseData = (response) => {
  if (!response?.data?.success) {
    throw new Error(response?.data?.message || '');
  }
  return response.data.data;
};

export async function fetchChannelPricingStatus() {
  return getResponseData(
    await API.get(CHANNEL_PRICING_IMPORT_ROUTES.status, {
      disableDuplicate: true,
    }),
  );
}

export async function fetchStoredChannels() {
  const data = getResponseData(
    await API.get(
      '/api/channel/?p=1&page_size=1000&id_sort=true&tag_mode=false&status=1',
    ),
  );
  const items = Array.isArray(data) ? data : data?.items || [];

  return items
    .filter(
      (channel) =>
        Number.isInteger(Number(channel.id)) &&
        Number(channel.id) > 0 &&
        Number(channel.status) === 1,
    )
    .map((channel) => ({
      id: Number(channel.id),
      name: channel.name || `#${channel.id}`,
      status: channel.status,
    }));
}

export async function previewChannelPricing(channelId) {
  return getResponseData(
    await API.post(CHANNEL_PRICING_IMPORT_ROUTES.preview, {
      channel_id: channelId,
    }),
  );
}

export async function applyChannelPricing(request) {
  return getResponseData(
    await API.post(CHANNEL_PRICING_IMPORT_ROUTES.apply, request),
  );
}

export async function setChannelPricingImportEnabled(enabled) {
  getResponseData(
    await API.put('/api/option/', {
      key: CHANNEL_PRICING_IMPORT_OPTION,
      value: String(enabled),
    }),
  );
}
