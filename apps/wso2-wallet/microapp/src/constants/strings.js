// Copyright (c) 2026 WSO2 LLC. (https://www.wso2.com).
//
// WSO2 LLC. licenses this file to you under the Apache License,
// Version 2.0 (the "License"); you may not use this file except
// in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

// nav bar
export const WALLET_APP_NAME = "Choreo Labs Wallet";
export const CONNECTED = "Connected";
export const CONNECTING = "Connecting";
export const NOT_CONNECTED = "Not Connected";

// home page
export const TOTAL_BALANCE = "Total Balance";
export const SEND = "Send";
export const REQUEST = "Request";
export const RECENT_ACTIVITIES = "Recent Activities";
export const VIEW_ALL = "View all";
export const WSO2_TOKEN = "O2C";

// receive coins page
export const RECEIVE_COINS_TITLE = "Request Coins";
export const AMOUNT_TO_RECEIVE = "Amount to Receive";
export const GENERATE_QR_CODE = "Generate QR Code";
export const SHARE_QR_CODE = "Share";
export const DOWNLOAD_QR_CODE = "Download";

// footer
export const WALLET = "Wallet";
export const APPS = "Apps";
export const PROFILE = "Profile";
export const HISTORY = "History";

// create wallet
export const CREATE_A_NEW_WALLET = "Create a new wallet";
export const CREATE_WALLET_CONFIRM = "This creates a new wallet and switches to it.";
export const WALLET_ADDRESS_COPIED = "Wallet address copied to clipboard";

// common actions
export const CONFIRM = "Confirm";
export const CREATE = "Create";
export const CANCEL = "Cancel";

// wallet details
export const SHOW_WALLET_ADDRESS = "Show Wallet Address";
export const WALLET_ADDRESS = "Public Wallet Address";
export const CONTINUE = "Continue";
export const COPY_TO_CLIPBOARD = "Copy to clipboard";
export const SWITCH_TO_THIS_WALLET = "Switch to this wallet";
export const SWITCH_WALLET_INFO =
  "Show this wallet's balance and activity across the app.";
export const ACTIVE_WALLET_INFO = "You're currently viewing this wallet.";
export const CONFIRM_SWITCH_WALLET =
  "Switch the app to show this wallet's balance and activity?";
export const CURRENTLY_VIEWING = "Currently viewing";
export const VIEWING_TAG = "Viewing";
export const SET_AS_DEFAULT = "Set as default";
export const DEFAULT_WALLET_LABEL = "Default wallet";
export const DEFAULT_TAG = "Default";
export const DEFAULT_REWARDS_INFO = "Coin rewards are received in this wallet.";
export const SET_DEFAULT_INFO =
  "Set this wallet as default to receive coin rewards here.";
export const CONFIRM_SET_DEFAULT =
  "Set this wallet as your default to receive coin rewards?";
export const SWITCHED_TO_WALLET = "Switched to this wallet";
export const DEFAULT_WALLET_UPDATED = "Default wallet updated";
export const ERROR_SWITCHING_WALLET = "Couldn't switch wallet";
export const ERROR_SETTING_DEFAULT = "Couldn't set default wallet";

export const OK = "Ok";
export const ERROR = "Error";
export const SUCCESS = "Success";
export const COPIED = "copied";

//Error messages
export const ERROR_RETRIEVE_WALLET_ADDRESS = "Couldn't load wallet address";
export const ERROR_READING_WALLET_DETAILS = "Couldn't load wallet details";
export const ERROR_WHEN_COPPING_DATA = "Couldn't copy to clipboard";
export const ERROR_FETCHING_LOCAL_TX_DETAILS =
  "Couldn't load transaction details";
export const ERROR_RESETTING_TX_VALUES = "Couldn't reset transaction values";
export const ERROR_SAVING_TX_DETAILS = "Couldn't save transaction details";
export const ERROR_CREATING_WALLET =
  "Couldn't create wallet. Please try again.";
export const ERROR_TRANSFERRING_TOKEN = "Transfer failed. Please try again.";

export const ERROR_BRIDGE_NOT_READY = "Connection not ready. Please try again.";

// Success messages
export const SUCCESS_TOKEN_TRANSFER = "Coins sent successfully";
export const SUCCESS_WALLET_CREATED = "Wallet created";

// Shared wallets
export const SHARED_TAG = "Shared";
export const READ_ONLY_TAG = "View only";
export const CAN_SEND_TAG = "Can send";
export const MANAGE_ACCESS = "Manage access";
export const MANAGE_ACCESS_INFO =
  "Name this wallet and choose who else can view or send from it.";
export const SHARED_WITH_YOU_INFO =
  "This wallet is shared with you. Only its owner can manage it.";
export const LEAVE_WALLET = "Leave this wallet";
export const CONFIRM_LEAVE_WALLET =
  "You will lose access to this wallet. Only its owner can add you back.";
export const LEFT_WALLET = "You left the wallet";
export const ERROR_LEAVING_WALLET = "Couldn't leave the wallet";
export const READ_ONLY_SEND_INFO =
  "You have view-only access to this wallet, so you can't send from it.";
export const ACCESS_LEVEL_READ = "View only";
export const ACCESS_LEVEL_READ_INFO = "Can see the balance and transaction history.";
export const ACCESS_LEVEL_TRANSACT = "View and send";
export const ACCESS_LEVEL_TRANSACT_INFO =
  "Can see the balance and history, and send coins from this wallet.";
export const ACCESS_LEVEL_QUESTION = "What can they do?";
export const ADD_A_PERSON = "Add a person";
export const OWNER_TAG = "Owner";
export const YOU = "You";
export const WALLET_NAME_INFO =
  "Shown to everyone with access, and to people sending coins to this wallet.";
export const WALLET_NAME = "Wallet name";
export const WALLET_NAME_PLACEHOLDER = "e.g. HR Team";
export const WALLET_NAME_NEEDS_SHARING =
  "Only shared wallets can be given a name. Add at least one person first.";
export const WALLET_NAME_SAVED = "Wallet name saved";
export const ERROR_SAVING_WALLET_NAME = "Couldn't save the wallet name";
export const PEOPLE_WITH_ACCESS = "People with access";
export const NO_ONE_HAS_ACCESS = "No one else has access yet.";
export const ADD_PERSON = "Give access";
export const ADD_PERSON_PLACEHOLDER = "Search by name or email";
export const PEOPLE_SUGGESTIONS = "Matching people";
export const SEARCH_PEOPLE_HINT =
  "Type at least 3 letters of a name to search, or enter a full email.";
export const NO_PEOPLE_FOUND =
  "No one found with that name. You can enter their full email instead.";
export const ACCESS_UPDATED = "Access updated";
export const ACCESS_REMOVED = "Access removed";
export const ERROR_LOADING_ACCESS = "Couldn't load who has access";
export const RETRY = "Retry";
export const ALREADY_HAS_ACCESS =
  "This person already has access. Change their level in the list instead.";
export const ERROR_UPDATING_ACCESS = "Couldn't update access";
export const NO_LONGER_HAS_ACCESS = "This person no longer has access to this wallet.";
export const REMOVE_ACCESS = "Remove access";
export const CONFIRM_REMOVE_ACCESS = "will no longer be able to use this wallet.";
export const REMOVE = "Remove";
export const ALLOW_SENDING = "Allow sending";
export const CONFIRM_ALLOW_SENDING = "will be able to send coins from this wallet.";
export const ALLOW = "Allow";
export const SAVE = "Save";

// Which wallet is being viewed, shown on the home screen
export const PERSONAL_WALLET = "Personal wallet";
export const SHARED_WALLET = "Shared wallet";
export const WALLET_ENDING_IN = "Wallet address ending in";
export const ACCESS_ONLY_YOU = "Only you";
export const ACCESS_SHARED_OWNER = "Shared · Owner";
export const ACCESS_SHARED_TRANSACT = "Shared · Can send";
export const ACCESS_SHARED_READ = "Shared · View only";
