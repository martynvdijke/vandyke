import 'dart:async';
import 'dart:convert';

import 'package:flutter_test/flutter_test.dart';
import 'package:http/http.dart' as http;
import 'package:http/testing.dart';
import 'package:shared_preferences/shared_preferences.dart';
import 'package:vandyke/src/api/api_client.dart';
import 'package:vandyke/src/notifications/push_service.dart';

const _configJson = {
  'enabled': true,
  'realtime': true,
  'web_push': true,
  'android': true,
  'vapid_public_key': 'vapid',
  'firebase': {
    'api_key': 'api',
    'app_id': 'app',
    'messaging_sender_id': 'sender',
    'project_id': 'project',
  },
};

class _FakeServer {
  int registers = 0;
  int unregisters = 0;

  ApiClient client({bool usable = true}) {
    return ApiClient(
      serverUrl: 'https://ledger.example',
      client: MockClient((request) async {
        if (request.url.path == '/api/v1/push/config') {
          return http.Response(
            jsonEncode({..._configJson, 'enabled': usable}),
            200,
            headers: {'content-type': 'application/json'},
          );
        }
        if (request.url.path == '/api/v1/push/devices') {
          if (request.method == 'POST') registers++;
          if (request.method == 'DELETE') unregisters++;
          return http.Response(
            '{}',
            200,
            headers: {'content-type': 'application/json'},
          );
        }
        return http.Response('{}', 404);
      }),
    );
  }
}

class _FakePush {
  final events = <String>[];
  bool initializeResult = true;
  bool permissionGranted = true;
  String? token = 'device-token';
  int initializes = 0;
  int permissionRequests = 0;
  int tokenReads = 0;
  int tokenDeletes = 0;
  Completer<void>? permissionGate;
  bool firebaseStarted = false;

  PushService service(ApiClient api, {bool usable = true}) {
    return PushService(
      api,
      initializer: (config) async {
        initializes++;
        events.add('initialize');
        return initializeResult;
      },
      permissionRequest: () async {
        permissionRequests++;
        events.add('permission');
        if (permissionGate != null) await permissionGate!.future;
        return permissionGranted;
      },
      tokenReader: () async {
        tokenReads++;
        events.add('token');
        return token;
      },
      tokenDeleter: () async {
        tokenDeletes++;
        events.add('deleteToken');
      },
      firebaseStarted: () => firebaseStarted,
    );
  }
}

Future<bool?> _storedChoice() async {
  final prefs = await SharedPreferences.getInstance();
  return prefs.getBool(notificationsEnabledKey);
}

void main() {
  TestWidgetsFlutterBinding.ensureInitialized();

  group('PushService.ensureEnabled', () {
    test('never chosen auto-enables, persists true and registers', () async {
      SharedPreferences.setMockInitialValues({});
      final server = _FakeServer();
      final fake = _FakePush();
      final service = fake.service(server.client());

      expect(await service.ensureEnabled(), isTrue);

      expect(fake.initializes, 1);
      expect(fake.permissionRequests, 1);
      expect(fake.tokenReads, 1);
      expect(server.registers, 1);
      expect(await _storedChoice(), isTrue);
      expect(fake.events, ['initialize', 'permission', 'token']);
    });

    test('explicit opt-out stays off without touching Firebase', () async {
      SharedPreferences.setMockInitialValues({notificationsEnabledKey: false});
      final server = _FakeServer();
      final fake = _FakePush();
      final service = fake.service(server.client());

      expect(await service.ensureEnabled(), isFalse);

      expect(fake.initializes, 0);
      expect(fake.permissionRequests, 0);
      expect(fake.tokenReads, 0);
      expect(server.registers, 0);
      expect(await _storedChoice(), isFalse);
    });

    test(
      'enabled choice restores Firebase without re-asking permission',
      () async {
        SharedPreferences.setMockInitialValues({notificationsEnabledKey: true});
        final server = _FakeServer();
        final fake = _FakePush();
        final service = fake.service(server.client());

        expect(await service.ensureEnabled(), isTrue);

        expect(fake.initializes, 1);
        expect(fake.permissionRequests, 0);
        expect(fake.tokenReads, 0);
        expect(server.registers, 0);
        expect(await _storedChoice(), isTrue);
      },
    );

    test(
      'denied permission persists an opt-out and does not register',
      () async {
        SharedPreferences.setMockInitialValues({});
        final server = _FakeServer();
        final fake = _FakePush()..permissionGranted = false;
        final service = fake.service(server.client());

        expect(await service.ensureEnabled(), isFalse);

        expect(fake.initializes, 1);
        expect(fake.permissionRequests, 1);
        expect(fake.tokenReads, 0);
        expect(server.registers, 0);
        expect(await _storedChoice(), isFalse);
      },
    );

    test('unusable server config never prompts or persists', () async {
      SharedPreferences.setMockInitialValues({});
      final server = _FakeServer();
      final fake = _FakePush();
      final service = fake.service(server.client(usable: false));

      expect(await service.ensureEnabled(), isFalse);

      expect(fake.initializes, 0);
      expect(fake.permissionRequests, 0);
      expect(await _storedChoice(), isNull);
    });

    test('concurrent calls share one attempt', () async {
      SharedPreferences.setMockInitialValues({});
      final server = _FakeServer();
      final fake = _FakePush()..permissionGate = Completer<void>();
      final service = fake.service(server.client());

      final first = service.ensureEnabled();
      final second = service.ensureEnabled();
      expect(identical(first, second), isTrue);
      fake.permissionGate!.complete();

      expect(await Future.wait([first, second]), [isTrue, isTrue]);
      expect(fake.initializes, 1);
      expect(fake.permissionRequests, 1);
      expect(server.registers, 1);
    });
  });

  group('PushService explicit enable/disable', () {
    test('enable overrides a stored opt-out', () async {
      SharedPreferences.setMockInitialValues({notificationsEnabledKey: false});
      final server = _FakeServer();
      final fake = _FakePush();
      final service = fake.service(server.client());

      expect(await service.enable(), isTrue);
      expect(fake.permissionRequests, 1);
      expect(server.registers, 1);
      expect(await _storedChoice(), isTrue);
    });

    test('disable unregisters and records the explicit opt-out', () async {
      SharedPreferences.setMockInitialValues({notificationsEnabledKey: true});
      final server = _FakeServer();
      final fake = _FakePush();
      final service = fake.service(server.client());

      await service.disable();

      expect(server.unregisters, 1);
      expect(fake.tokenDeletes, 1);
      expect(await _storedChoice(), isFalse);
    });

    test('sign-out unregister does not record an opt-out', () async {
      SharedPreferences.setMockInitialValues({notificationsEnabledKey: true});
      final server = _FakeServer();
      final fake = _FakePush();
      final service = fake.service(server.client());

      await service.unregister();

      expect(server.unregisters, 1);
      expect(fake.tokenDeletes, 1);
      expect(await _storedChoice(), isTrue);
    });
  });

  group('PushService.isEnabled', () {
    test('is only true for an on choice with a usable server', () async {
      final server = _FakeServer();
      final fake = _FakePush();

      SharedPreferences.setMockInitialValues({});
      expect(await fake.service(server.client()).isEnabled(), isFalse);

      SharedPreferences.setMockInitialValues({notificationsEnabledKey: true});
      expect(await fake.service(server.client()).isEnabled(), isTrue);

      SharedPreferences.setMockInitialValues({notificationsEnabledKey: true});
      expect(
        await fake.service(server.client(usable: false)).isEnabled(),
        isFalse,
      );
    });
  });
}
