import unittest
from unittest.mock import patch
import numpy as np
from bluetooth_test import OutputQueue, select_output, verify_progress
from calibrate import CalError

class BluetoothTest(unittest.TestCase):
    def test_channel_isolation_and_silence(self):
        q=OutputQueue(); q.enqueue(np.array([.01,.02,.03]),0)
        out=np.empty((5,2),np.float32); q.callback(out,5,None,None)
        np.testing.assert_allclose(out[:,0],[.01,.02,.03,0,0])
        self.assertTrue(np.all(out[:,1]==0)); self.assertTrue(q.done.is_set())
        q.callback(out,5,None,None); self.assertTrue(np.all(out==0))
        q.enqueue(np.array([.1,.12]),1); q.callback(out,5,None,None)
        self.assertTrue(np.all(out[:,0]==0)); self.assertAlmostEqual(float(out[0,1]),.1)
    def test_full_chain_stimulus_has_headroom(self):
        from bluetooth_test import test_signal
        x=test_signal()
        self.assertGreater(float(np.sqrt(np.mean(x*x))),.15)
        self.assertLess(float(np.max(np.abs(x))),.85)
        q=OutputQueue(); q.enqueue(x,0)
        with self.assertRaises(CalError):OutputQueue().enqueue(np.array([.99]),0)

    def test_only_old_bluetooth_output(self):
        rows=[dict(id=104,name='Станция Стрит',uid='02-00-00-00-00-11:output',transport='blue',output_volume_1=.7,output_volume_2=.7)]
        self.assertEqual(select_output(rows)['id'],104)
        for key,value in [('uid','02-00-00-00-00-21:output'),('transport','bltn'),('output_volume_2',.5)]:
            bad=[dict(rows[0],**{key:value})]
            with self.assertRaises(CalError): select_output(bad)
    def test_requires_actual_bridge_and_tee_progress(self):
        old={'frames':100,'sent':100,'tcp_writes':100,'continuity_lost':0,'tcp_write_fail':0}
        new=dict(old,frames=48100,sent=200,tcp_writes=200)
        verify_progress(old,new)
        with self.assertRaises(CalError): verify_progress(old,old)
        with self.assertRaises(CalError): verify_progress(old,dict(new,continuity_lost=1))

    def test_min_level_is_explicit_and_keeps_three_baseline_levels(self):
        from bluetooth_test import cli, levels_from
        self.assertEqual(levels_from(60), (60, 70, 80))
        self.assertEqual(levels_from(40), (40, 50, 60, 70, 80))
        with patch('bluetooth_test.run', return_value=0) as run:
            self.assertEqual(cli(['--live', '--min-level', '60']), 0)
            self.assertEqual(run.call_args.args[0].min_level, 60)

    def test_missing_or_example_bluetooth_uid_fails_before_hardware(self):
        from bluetooth_test import OUTPUT_UID, run
        for env in ({}, {'STEREO_BT_OUTPUT_UID': OUTPUT_UID}):
            with patch.dict('os.environ', env, clear=True), patch('bluetooth_test.s.device_metadata') as hw:
                with self.assertRaisesRegex(CalError, 'STEREO_BT_OUTPUT_UID'):
                    run(None)
                hw.assert_not_called()
